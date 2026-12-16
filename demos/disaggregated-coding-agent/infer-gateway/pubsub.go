// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultPubSubAPIBase    = "https://pubsub.googleapis.com/v1"
	defaultMetadataTokenURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
)

// PubSubRequest matches github.com/llm-d/llm-d-async/api@v1.1.0 PubSubRequest.
type PubSubRequest struct {
	ID              string            `json:"id"`
	Created         int64             `json:"created"`
	Deadline        int64             `json:"deadline"`
	Payload         json.RawMessage   `json:"payload"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Endpoint        string            `json:"endpoint,omitempty"`
	Model           string            `json:"model,omitempty"`
	PubSubID        string            `json:"pubsub_id,omitempty"`
	ResultQueueName string            `json:"result_queue_name,omitempty"`
}

// ResultMessage matches github.com/llm-d/llm-d-async/api@v1.1.0 ResultMessage
// and xplane protocol.ResultMessage.
type ResultMessage struct {
	ID              string            `json:"id"`
	StatusCode      int               `json:"status_code,omitempty"`
	Payload         string            `json:"payload,omitempty"`
	PayloadEncoding string            `json:"payload_encoding,omitempty"`
	ContentType     string            `json:"content_type,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	ErrorCode       string            `json:"error_code,omitempty"`
	ErrorMessage    string            `json:"error_message,omitempty"`
}

// PubSubPushMessage matches GCP Pub/Sub push message format consumed by xplane.
type PubSubPushMessage struct {
	Data        string            `json:"data"`
	MessageID   string            `json:"messageId"`
	Attributes  map[string]string `json:"attributes,omitempty"`
	PublishTime string            `json:"publishTime"`
}

// PubSubPushEnvelope matches xplane protocol.PubSubPushEnvelope.
type PubSubPushEnvelope struct {
	Message      PubSubPushMessage `json:"message"`
	Subscription string            `json:"subscription"`
}

type receivedPubSubMessage struct {
	AckID   string            `json:"ackId"`
	Message PubSubPushMessage `json:"message"`
}

// PubSubClient is a pure-stdlib GCP Cloud Pub/Sub REST v1 client authenticated
// via GKE Workload Identity metadata tokens (or an explicit bearer token).
type PubSubClient struct {
	projectID        string
	reqTopic         string
	resSub           string
	apiBase          string
	metadataTokenURL string
	staticToken      string
	skipAuth         bool
	httpClient       *http.Client

	tokMu     sync.Mutex
	tokValue  string
	tokExpiry time.Time
}

// PubSubConfig configures PubSubClient.
type PubSubConfig struct {
	ProjectID        string
	ReqTopic         string
	ResSub           string
	APIBase          string
	MetadataTokenURL string
	StaticToken      string
	SkipAuth         bool
	HTTPClient       *http.Client
}

// NewPubSubClient validates cfg and creates a PubSubClient.
func NewPubSubClient(cfg PubSubConfig) (*PubSubClient, error) {
	project := strings.TrimSpace(cfg.ProjectID)
	reqTopic := strings.TrimSpace(cfg.ReqTopic)
	resSub := strings.TrimSpace(cfg.ResSub)
	if project == "" || reqTopic == "" || resSub == "" {
		return nil, errors.New("pubsub: project_id, req_topic, and res_sub are required")
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if apiBase == "" {
		apiBase = defaultPubSubAPIBase
	}
	metaURL := strings.TrimSpace(cfg.MetadataTokenURL)
	if metaURL == "" {
		metaURL = defaultMetadataTokenURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 65 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     90 * time.Second,
			},
		}
	}
	return &PubSubClient{
		projectID:        project,
		reqTopic:         reqTopic,
		resSub:           resSub,
		apiBase:          apiBase,
		metadataTokenURL: metaURL,
		staticToken:      strings.TrimSpace(cfg.StaticToken),
		skipAuth:         cfg.SkipAuth,
		httpClient:       client,
	}, nil
}

// SubscriptionPath returns the canonical GCP Pub/Sub subscription resource name.
func (c *PubSubClient) SubscriptionPath() string {
	if strings.HasPrefix(c.resSub, "projects/") {
		return c.resSub
	}
	return fmt.Sprintf("projects/%s/subscriptions/%s", url.PathEscape(c.projectID), url.PathEscape(c.resSub))
}

// TopicPath returns the canonical GCP Pub/Sub topic resource name.
func (c *PubSubClient) TopicPath() string {
	if strings.HasPrefix(c.reqTopic, "projects/") {
		return c.reqTopic
	}
	return fmt.Sprintf("projects/%s/topics/%s", url.PathEscape(c.projectID), url.PathEscape(c.reqTopic))
}

func (c *PubSubClient) bearerToken(ctx context.Context) (string, error) {
	if c.skipAuth {
		return "", nil
	}
	if c.staticToken != "" {
		return c.staticToken, nil
	}
	c.tokMu.Lock()
	if c.tokValue != "" && time.Now().Before(c.tokExpiry.Add(-60*time.Second)) {
		tok := c.tokValue
		c.tokMu.Unlock()
		return tok, nil
	}
	c.tokMu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.metadataTokenURL, nil)
	if err != nil {
		return "", fmt.Errorf("build metadata token request: %w", err)
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch Workload Identity token from %s: %w", c.metadataTokenURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", fmt.Errorf("read metadata token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token server HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode metadata token: %w", err)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return "", errors.New("metadata token response missing access_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	c.tokMu.Lock()
	c.tokValue = parsed.AccessToken
	c.tokExpiry = time.Now().Add(ttl)
	c.tokMu.Unlock()
	return parsed.AccessToken, nil
}

// PublishRequest publishes a llm-d-async v1.1.0 PubSubRequest to the configured request topic.
func (c *PubSubClient) PublishRequest(ctx context.Context, msg PubSubRequest, attrs map[string]string) (string, error) {
	wireJSON, err := json.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("marshal PubSubRequest: %w", err)
	}
	pubBody := map[string]any{
		"messages": []map[string]any{
			{
				"data":       base64.StdEncoding.EncodeToString(wireJSON),
				"attributes": attrs,
			},
		},
	}
	raw, err := json.Marshal(pubBody)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/%s:publish", c.apiBase, c.TopicPath())
	respBody, err := c.doAuthedPOST(ctx, endpoint, raw)
	if err != nil {
		return "", fmt.Errorf("pubsub publish %s: %w", c.TopicPath(), err)
	}
	var out struct {
		MessageIDs []string `json:"messageIds"`
	}
	if err := json.Unmarshal(respBody, &out); err == nil && len(out.MessageIDs) > 0 {
		return out.MessageIDs[0], nil
	}
	return "", nil
}

// PullResults pulls up to maxMessages from the configured results subscription.
func (c *PubSubClient) PullResults(ctx context.Context, maxMessages int) ([]receivedPubSubMessage, error) {
	if maxMessages <= 0 {
		maxMessages = 16
	}
	raw, _ := json.Marshal(map[string]int{"maxMessages": maxMessages})
	endpoint := fmt.Sprintf("%s/%s:pull", c.apiBase, c.SubscriptionPath())
	respBody, err := c.doAuthedPOST(ctx, endpoint, raw)
	if err != nil {
		return nil, fmt.Errorf("pubsub pull %s: %w", c.SubscriptionPath(), err)
	}
	var out struct {
		ReceivedMessages []receivedPubSubMessage `json:"receivedMessages"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("decode pubsub pull response: %w", err)
	}
	return out.ReceivedMessages, nil
}

// Ack acknowledges processed Pub/Sub messages by ackId.
func (c *PubSubClient) Ack(ctx context.Context, ackIDs []string) error {
	if len(ackIDs) == 0 {
		return nil
	}
	raw, _ := json.Marshal(map[string][]string{"ackIds": ackIDs})
	endpoint := fmt.Sprintf("%s/%s:acknowledge", c.apiBase, c.SubscriptionPath())
	_, err := c.doAuthedPOST(ctx, endpoint, raw)
	if err != nil {
		return fmt.Errorf("pubsub ack %s: %w", c.SubscriptionPath(), err)
	}
	return nil
}

func (c *PubSubClient) doAuthedPOST(ctx context.Context, endpoint string, body []byte) ([]byte, error) {
	tok, err := c.bearerToken(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}
