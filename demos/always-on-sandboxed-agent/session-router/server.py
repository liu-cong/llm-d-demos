#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Headless OpenAI-compatible Session Router for Agent Substrate + llm-d."""

from __future__ import annotations

import asyncio
from dataclasses import dataclass, field
import hashlib
import json
import logging
import math
import os
import pathlib
import re
import ssl
import time
from typing import Any, AsyncIterator
from urllib.parse import urlsplit
import uuid

import aiohttp
from aiohttp import web

LOGGER = logging.getLogger("session-router")
_K8S_NAME_RE = re.compile(r"^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$")
_HEADER_TOKEN_RE = re.compile(r"^[A-Za-z0-9._:-]{1,128}$")
_ACTOR_NAME_RE = re.compile(r"^agent-[0-9a-f]{32}$")
_TOOLSET_NAME_RE = re.compile(r"^[a-z0-9][a-z0-9_-]{0,63}$")
_DEFAULT_HERMES_TOOLSETS: tuple[str, ...] = ("terminal", "file")
_MAX_SSE_BUF_BYTES = 1024 * 1024


class RouterValidationError(ValueError):
    """Raised when untrusted config or request input fails boundary validation."""


class SubstrateCommandError(RuntimeError):
    """Raised when a kubectl-ate lifecycle command fails."""


def _err(message: str, status: int, detail: str = "") -> web.Response:
    err: dict[str, Any] = {"message": message}
    if detail:
        err["detail"] = detail
    return web.json_response({"error": err}, status=status)


def _num(src: dict[str, str], key: str, default: Any, kind: type) -> Any:
    raw = src.get(key, "").strip()
    if not raw:
        return default
    try:
        val = kind(raw)
    except ValueError as exc:
        raise RouterValidationError(f"{key} must be {kind.__name__}, got {raw!r}") from exc
    if kind is float and not math.isfinite(val):
        raise RouterValidationError(f"{key} must be finite, got {raw!r}")
    return val


@dataclass(frozen=True)
class RouterConfig:
    port: int = 8090
    host: str = "0.0.0.0"
    atenet_addr: str = "atenet-router.ate-system.svc:443"
    router_cert_dir: str = "/run/router-client"
    atespace: str = "agent-hermes-interactive"
    actor_template: str = "hermes"
    actor_templates: tuple[str, ...] = ()
    egress_policy_path: str = "/etc/session-router/egress-policy.yaml"
    hermes_key_file: str = "/var/run/secrets/hermes/HERMES_API_KEY"
    hermes_api_key: str = ""
    model_name: str = "Qwen/Qwen3-32B"
    inference_objective: str = "premium-traffic"
    session_id_header: str = "X-Session-Id"
    idle_timeout_seconds: float = 60.0
    idle_poll_interval_seconds: float = 5.0
    router_timeout_seconds: float = 600.0
    wake_retry_attempts: int = 3
    wake_retry_delay_seconds: float = 2.0
    template_cache_ttl_seconds: float = 15.0
    ate_api_endpoint: str = ""
    ate_token_file: str = "/var/run/ate/token"
    controller: str = "substrate"
    ax_server_url: str = ""
    ax_gateway_name: str = "llmd-egress"
    ax_bin: str = "ax"
    # AX release v0.4.0 has only `apply`; `create` is for newer AX builds (after google/ax#874).
    ax_apply_cmd: str = "apply"
    ax_task_commands: tuple[str, ...] = ()
    hermes_toolsets: tuple[str, ...] = _DEFAULT_HERMES_TOOLSETS
    actor_port: int = 80
    router_connect_url: str = ""
    local_demo_mode: bool = False

    def __post_init__(self) -> None:
        if not (1 <= self.port <= 65535):
            raise RouterValidationError(f"PORT out of range: {self.port}")
        if not _K8S_NAME_RE.fullmatch(self.atespace) or not _K8S_NAME_RE.fullmatch(self.actor_template):
            raise RouterValidationError("Invalid ATESPACE or ACTOR_TEMPLATE")
        if self.actor_templates:
            deduped = list(dict.fromkeys(str(t).strip() for t in self.actor_templates))
            if any(not t or not _K8S_NAME_RE.fullmatch(t) for t in deduped):
                raise RouterValidationError(f"Invalid ACTOR_TEMPLATES: {self.actor_templates!r}")
            if self.actor_template not in deduped:
                deduped.insert(0, self.actor_template)
            object.__setattr__(self, "actor_templates", tuple(deduped))
        if not _HEADER_TOKEN_RE.fullmatch(self.inference_objective):
            raise RouterValidationError(f"Invalid INFERENCE_OBJECTIVE: {self.inference_objective!r}")
        if not _HEADER_TOKEN_RE.fullmatch(self.session_id_header) or ":" in self.session_id_header:
            raise RouterValidationError(f"Invalid SESSION_ID_HEADER: {self.session_id_header!r}")
        for attr in ("idle_timeout_seconds", "idle_poll_interval_seconds", "router_timeout_seconds", "template_cache_ttl_seconds"):
            if not math.isfinite(getattr(self, attr)) or getattr(self, attr) <= 0:
                raise RouterValidationError(f"{attr} must be finite and > 0")
        if self.wake_retry_attempts < 1 or not math.isfinite(self.wake_retry_delay_seconds) or self.wake_retry_delay_seconds < 0:
            raise RouterValidationError("Invalid wake retry configuration")
        if not self.atenet_addr.strip():
            raise RouterValidationError("ATENET_ADDR must not be empty")
        if self.controller not in ("substrate", "ax"):
            raise RouterValidationError(f"CONTROLLER must be 'substrate' or 'ax', got {self.controller!r}")
        if not (1 <= self.actor_port <= 65535):
            raise RouterValidationError(f"ACTOR_PORT out of range: {self.actor_port}")
        if self.ax_server_url and (any(c.isspace() for c in self.ax_server_url) or self.ax_server_url.startswith("-")):
            raise RouterValidationError(f"Invalid AX_SERVER_URL: {self.ax_server_url!r}")
        if self.ax_gateway_name and not _K8S_NAME_RE.fullmatch(self.ax_gateway_name):
            raise RouterValidationError(f"Invalid AX_GATEWAY_NAME: {self.ax_gateway_name!r}")
        if self.ax_apply_cmd not in ("create", "apply"):
            raise RouterValidationError(f"AX_APPLY_CMD must be 'create' or 'apply', got {self.ax_apply_cmd!r}")
        if not self.ax_bin.strip():
            raise RouterValidationError("AX_BIN must not be empty")
        if self.hermes_toolsets:
            deduped_ts = list(dict.fromkeys(str(t).strip() for t in self.hermes_toolsets))
            if any(not t or not _TOOLSET_NAME_RE.fullmatch(t) for t in deduped_ts):
                raise RouterValidationError(f"Invalid HERMES_TOOLSETS: {self.hermes_toolsets!r}")
            object.__setattr__(self, "hermes_toolsets", tuple(deduped_ts))

    @property
    def router_base_url(self) -> str:
        raw = self.atenet_addr.strip().rstrip("/")
        return raw if raw.startswith(("http://", "https://")) else f"https://{raw}"

    @property
    def router_connect_base_url(self) -> str:
        raw = self.router_connect_url.strip().rstrip("/")
        if raw:
            return raw if raw.startswith(("http://", "https://")) else f"https://{raw}"
        parsed = urlsplit(self.router_base_url)
        host = parsed.hostname or "atenet-router.ate-system.svc"
        if ":" in host:
            host = f"[{host}]"
        return f"{parsed.scheme}://{host}:8444"

    def resolve_hermes_api_key(self, actor_template: str | None = None) -> str | None:
        tpl = (actor_template.strip() if actor_template and actor_template.strip() else self.actor_template).lower()
        if tpl != "hermes" and not tpl.startswith("hermes-"):
            return None
        if self.hermes_api_key.strip():
            return self.hermes_api_key.strip()
        p = pathlib.Path(self.hermes_key_file)
        if p.is_file() and (key := p.read_text(encoding="utf-8").strip()):
            return key
        if self.local_demo_mode:
            return "local-demo-key"
        raise RuntimeError("HERMES_API_KEY is not configured")

    @classmethod
    def from_env(cls, env: dict[str, str] | None = None) -> "RouterConfig":
        src = os.environ if env is None else env
        g = lambda k, d: src.get(k, d).strip() or d
        local = src.get("LOCAL_DEMO_MODE", "").strip().lower() in ("1", "true", "yes", "on")
        local_actor = src.get("LOCAL_ACTOR_URL", "").strip()
        addr = local_actor if (local and local_actor) else g(
            "ATENET_ADDR",
            "http://127.0.0.1:8087" if local else "atenet-router.ate-system.svc:443",
        )
        default_templates = ("hermes", "opencode") if local else ()
        raw_templates = tuple(t.strip() for t in src.get("ACTOR_TEMPLATES", "").split(",") if t.strip())
        controller = g("CONTROLLER", "substrate").lower()
        raw_ax_cmds = src.get("AX_TASK_COMMANDS", "").strip()
        ax_task_commands: tuple[str, ...] = ()
        if raw_ax_cmds:
            try:
                parsed_cmds = json.loads(raw_ax_cmds)
            except ValueError as exc:
                raise RouterValidationError(f"AX_TASK_COMMANDS must be a JSON string array: {exc}") from exc
            if not isinstance(parsed_cmds, list) or not all(isinstance(c, str) for c in parsed_cmds):
                raise RouterValidationError("AX_TASK_COMMANDS must be a JSON string array")
            ax_task_commands = tuple(parsed_cmds)
        hermes_toolsets = (
            tuple(t.strip() for t in src["HERMES_TOOLSETS"].split(",") if t.strip())
            if "HERMES_TOOLSETS" in src
            else _DEFAULT_HERMES_TOOLSETS
        )
        return cls(
            port=_num(src, "PORT", 8090, int),
            host=g("HOST", "0.0.0.0"),
            atenet_addr=addr,
            router_cert_dir=g("ROUTER_CERT_DIR", "/run/router-client"),
            atespace=g("ATESPACE", "local-demo" if local else "agent-hermes-interactive"),
            actor_template=g("ACTOR_TEMPLATE", "hermes"),
            actor_templates=raw_templates or default_templates,
            egress_policy_path=src["EGRESS_POLICY_PATH"].strip() if "EGRESS_POLICY_PATH" in src else ("" if (local or controller == "ax") else "/etc/session-router/egress-policy.yaml"),
            hermes_key_file=g("HERMES_KEY_FILE", "/var/run/secrets/hermes/HERMES_API_KEY"),
            hermes_api_key=src.get("HERMES_API_KEY", "").strip(),
            model_name=g("MODEL_NAME", "Qwen/Qwen3-32B"),
            inference_objective=g("INFERENCE_OBJECTIVE", "premium-traffic"),
            session_id_header=g("SESSION_ID_HEADER", "X-Session-Id"),
            idle_timeout_seconds=_num(src, "IDLE_TIMEOUT_SECONDS", 60.0, float),
            idle_poll_interval_seconds=_num(src, "IDLE_POLL_INTERVAL_SECONDS", 5.0, float),
            router_timeout_seconds=_num(src, "ROUTER_TIMEOUT_SECONDS", 600.0, float),
            wake_retry_attempts=_num(src, "WAKE_RETRY_ATTEMPTS", 3, int),
            wake_retry_delay_seconds=_num(src, "WAKE_RETRY_DELAY_SECONDS", 2.0, float),
            template_cache_ttl_seconds=_num(src, "TEMPLATE_CACHE_TTL_SECONDS", 15.0, float),
            ate_api_endpoint=src.get("ATE_API_ENDPOINT", "").strip(),
            ate_token_file=src.get("ATE_TOKEN_FILE", "/var/run/ate/token").strip(),
            controller=controller,
            ax_server_url=src.get("AX_SERVER_URL", "").strip(),
            ax_gateway_name=src["AX_GATEWAY_NAME"].strip() if "AX_GATEWAY_NAME" in src else "llmd-egress",
            ax_bin=g("AX_BIN", "ax"),
            ax_apply_cmd=g("AX_APPLY_CMD", "apply").lower(),
            ax_task_commands=ax_task_commands,
            hermes_toolsets=hermes_toolsets,
            actor_port=_num(src, "ACTOR_PORT", 80, int),
            router_connect_url=src.get("ROUTER_CONNECT_URL", "").strip(),
            local_demo_mode=local,
        )


def derive_actor_name(session_id: str, actor_template: str) -> str:
    return f"agent-{hashlib.sha256(f'{session_id}\0{actor_template}'.encode()).hexdigest()[:32]}"


def parse_actor_template_names(raw_json: str) -> list[str]:
    """Extract only K8s-safe template names from kubectl-ate JSON (never env/secrets)."""
    try:
        data = json.loads(raw_json)
    except ValueError as exc:
        raise SubstrateCommandError(f"Invalid actor-templates JSON: {exc}") from exc
    items = data if isinstance(data, list) else (
        (data.get("items") or data.get("actorTemplates") or data.get("actor_templates") or ([data] if "metadata" in data else []))
        if isinstance(data, dict) else []
    )
    names: list[str] = []
    for item in items:
        if isinstance(item, dict) and isinstance(item.get("metadata"), dict):
            name = str(item["metadata"].get("name") or "").strip()
            if name and _K8S_NAME_RE.fullmatch(name) and name not in names:
                names.append(name)
    return names


def format_tool_progress_markdown(raw_data: str) -> str | None:
    """Translate an agent.tool.progress / hermes.tool.progress JSON frame to Markdown."""
    try:
        obj = json.loads(raw_data)
    except ValueError:
        return None
    if not isinstance(obj, dict):
        return None
    tool = str(obj.get("tool") or "").replace("`", "").replace("\n", " ").strip()[:64]
    if not tool:
        return None
    label = str(obj.get("label") or "").replace("`", "").replace("\n", " ").strip()[:160]
    status = str(obj.get("status") or "running").strip().lower()
    is_error = bool(obj.get("is_error")) or status in ("error", "failed")
    dur = obj.get("duration_ms")
    dur_str = f" ({float(dur):.0f} ms)" if isinstance(dur, (int, float)) and not isinstance(dur, bool) and math.isfinite(dur) and dur >= 0 else ""
    if is_error:
        return f"\n> *Tool `{tool}` failed{dur_str}*\n"
    if status in ("completed", "done", "success"):
        return f"\n> *Tool `{tool}` completed{dur_str}*\n"
    return f"\n> *Running tool `{tool}`: `{label}`...*\n" if label else f"\n> *Running tool `{tool}`...*\n"


async def iter_sse_frames(content: aiohttp.StreamReader, deadline: float) -> AsyncIterator[tuple[str | None, str]]:
    """Incrementally yield `(event_name, data_str)` SSE frames within deadline."""
    buf, event, data, size, drop = bytearray(), None, [], 0, False
    async for chunk in content.iter_any():
        if time.monotonic() > deadline:
            raise asyncio.TimeoutError()
        buf.extend(chunk)
        while (nl := buf.find(b"\n")) >= 0:
            raw = bytes(buf[:nl]).rstrip(b"\r")
            del buf[: nl + 1]
            if not raw:
                if not drop and data:
                    yield (event, "\n".join(data))
                event, data, size, drop = None, [], 0, False
            elif not drop and not raw.startswith(b":"):
                if size + len(raw) > _MAX_SSE_BUF_BYTES:
                    event, data, size, drop = None, [], 0, True
                else:
                    size += len(raw)
                    line = raw.decode("utf-8", errors="replace")
                    if line.startswith("event:"):
                        event = line[6:].strip() or None
                    elif line.startswith("data:"):
                        data.append(line[6:] if line.startswith("data: ") else line[5:])
        if len(buf) > _MAX_SSE_BUF_BYTES:
            buf.clear()
            event, data, size, drop = None, [], 0, True
    if not drop and data:
        yield (event, "\n".join(data))


class SubstrateController:
    """Manages Agent Substrate ActorTemplate discovery and actor lifecycle."""

    def __init__(self, config: RouterConfig, *, command_timeout: float = 30.0) -> None:
        self._cfg, self._timeout = config, command_timeout
        self.suspended_actors: list[str] = []

    async def _run(self, subargs: list[str], *, ignore_exists: bool = False) -> str:
        argv = ["kubectl", "ate"]
        if self._cfg.ate_api_endpoint:
            argv.extend(["--endpoint", self._cfg.ate_api_endpoint])
        if self._cfg.ate_token_file and (tp := pathlib.Path(self._cfg.ate_token_file)).is_file():
            argv.extend(["--token-file", str(tp)])
        proc = await asyncio.create_subprocess_exec(*(argv + subargs), stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE)
        try:
            stdout, stderr = await asyncio.wait_for(proc.communicate(), timeout=self._timeout)
        except asyncio.TimeoutError as exc:
            proc.kill()
            await proc.wait()
            raise SubstrateCommandError(f"kubectl ate timed out after {self._timeout:.0f}s") from exc
        out, err = stdout.decode("utf-8", errors="replace"), stderr.decode("utf-8", errors="replace").strip()
        if proc.returncode != 0:
            msg = err or out.strip()
            if ignore_exists and "already exists" in msg.lower():
                return out
            raise SubstrateCommandError(f"kubectl ate exited {proc.returncode}: {msg}")
        return out

    async def list_actor_templates(self) -> list[str]:
        if self._cfg.local_demo_mode:
            return list(self._cfg.actor_templates or (self._cfg.actor_template,))
        return parse_actor_template_names(await self._run(["get", "actor-templates", "-a", self._cfg.atespace, "-o", "json"]))

    async def create_actor(self, actor_name: str, *, actor_template: str) -> None:
        if self._cfg.local_demo_mode:
            return
        if not _ACTOR_NAME_RE.fullmatch(actor_name):
            raise RouterValidationError(f"Invalid actor_name: {actor_name!r}")
        if not _K8S_NAME_RE.fullmatch(actor_template):
            raise RouterValidationError(f"Invalid actor_template: {actor_template!r}")
        await self._run(["create", "actor", "-a", self._cfg.atespace, "--template", actor_template, actor_name], ignore_exists=True)

    async def apply_egress_policy(self, actor_name: str, policy_path: str) -> None:
        if self._cfg.local_demo_mode or not policy_path:
            return
        if not _K8S_NAME_RE.fullmatch(actor_name):
            raise RouterValidationError(f"Invalid actor_name: {actor_name!r}")
        resolved = str(pathlib.Path(policy_path).resolve())
        if not os.path.isfile(resolved):
            raise SubstrateCommandError(f"EgressPolicy file not found: {resolved}")
        await self._run(["create", "egress-policy", actor_name, "-a", self._cfg.atespace, "-f", resolved], ignore_exists=True)

    async def suspend_actor(self, actor_name: str) -> None:
        if self._cfg.local_demo_mode:
            self.suspended_actors.append(actor_name)
            return
        if not _ACTOR_NAME_RE.fullmatch(actor_name):
            raise RouterValidationError(f"Invalid actor_name: {actor_name!r}")
        await self._run(["suspend", "actor", "-a", self._cfg.atespace, actor_name])


def _is_hermes_template(name: str) -> bool:
    tpl = name.strip().lower()
    return tpl == "hermes" or tpl.startswith("hermes-")


def _default_hermes_commands(
    toolsets: list[str] | tuple[str, ...] = _DEFAULT_HERMES_TOOLSETS,
) -> list[str]:
    cleaned = [str(t).strip() for t in toolsets]
    if any(not t or not _TOOLSET_NAME_RE.fullmatch(t) for t in cleaned):
        raise RouterValidationError(f"Invalid HERMES_TOOLSETS: {toolsets!r}")
    toolsets_literal = json.dumps(json.dumps(cleaned))
    script = (
        "set -eu; "
        "export HOME=/workspace HERMES_HOME=/workspace/.hermes; "
        'mkdir -p "$HERMES_HOME"; '
        "python3 -c 'import os, re, string; "
        's = string.Template(open("/opt/hermes/config.yaml.tmpl", encoding="utf-8").read()).substitute(os.environ); '
        's = re.sub(r"(?m)^([ \\t]*api_server:[ \\t]*)\\[\\][ \\t]*$", r"\\g<1>" + ' + toolsets_literal + ", s); "
        's = re.sub(r"(?m)^([ \\t]*port:[ \\t]*)80[ \\t]*$", r"\\g<1>" + os.environ.get("API_SERVER_PORT", "8080"), s); '
        'open(os.path.join(os.environ["HERMES_HOME"], "config.yaml"), "w", encoding="utf-8").write(s)\'; '
        '[ -f "$HOME/AGENTS.md" ] || [ ! -f /opt/hermes/hermes-persona.md ] || cp /opt/hermes/hermes-persona.md "$HOME/AGENTS.md"; '
        'touch "${WARMUP_DONE_FILE:-/tmp/agent-warmup-done}"; '
        "exec hermes gateway run"
    )
    return ["/bin/sh", "-c", script]


def render_ax_task_yaml(
    *,
    atespace: str,
    task_name: str,
    ate_template: str,
    gateway_name: str = "",
    commands: list[str] | tuple[str, ...] = (),
    env: list[tuple[str, str]] = (),
) -> str:
    """Render a minimal ax.io/v1alpha1 Task manifest without requiring PyYAML."""
    lines = [
        "apiVersion: ax.io/v1alpha1",
        "kind: Task",
        "metadata:",
        f"  name: {json.dumps(task_name)}",
        f"  atespace: {json.dumps(atespace)}",
        "spec:",
        "  profile:",
        "    ateTemplate:",
        f"      name: {json.dumps(ate_template)}",
    ]
    if gateway_name:
        lines.extend(["  gateway:", f"    name: {json.dumps(gateway_name)}"])
    if commands:
        lines.append("  commands:")
        for arg in commands:
            lines.append(f"    - {json.dumps(arg)}")
    if env:
        lines.append("  env:")
        for k, v in env:
            lines.append(f"    - name: {json.dumps(k)}")
            lines.append(f"      value: {json.dumps(v)}")
    return "\n".join(lines) + "\n"


class AXController(SubstrateController):
    """Manages AX (ax.io/v1alpha1) Task lifecycle via the `ax` CLI."""

    def __init__(self, config: RouterConfig, *, command_timeout: float | None = None) -> None:
        if command_timeout is None:
            command_timeout = _num(os.environ, "AX_COMMAND_TIMEOUT_SECONDS", 120.0, float)
        if not math.isfinite(command_timeout) or command_timeout <= 0:
            raise RouterValidationError(f"AX_COMMAND_TIMEOUT_SECONDS must be finite and > 0, got {command_timeout!r}")
        super().__init__(config, command_timeout=command_timeout)

    async def _run_ax(
        self,
        subargs: list[str],
        *,
        stdin_text: str | None = None,
        ignore_exists: bool = False,
    ) -> tuple[str, bool]:
        argv = [self._cfg.ax_bin]
        if self._cfg.ax_server_url:
            argv.extend(["--server", self._cfg.ax_server_url])
        proc = await asyncio.create_subprocess_exec(
            *(argv + subargs),
            stdin=asyncio.subprocess.PIPE if stdin_text is not None else None,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
        )
        payload = stdin_text.encode("utf-8") if stdin_text is not None else None
        try:
            stdout, stderr = await asyncio.wait_for(proc.communicate(input=payload), timeout=self._timeout)
        except asyncio.TimeoutError as exc:
            proc.kill()
            await proc.wait()
            raise SubstrateCommandError(f"ax timed out after {self._timeout:.0f}s") from exc
        out = stdout.decode("utf-8", errors="replace")
        err = stderr.decode("utf-8", errors="replace").strip()
        if proc.returncode != 0:
            msg = err or out.strip()
            low = msg.lower()
            if ignore_exists and ("already exists" in low or "alreadyexists" in low):
                return out, True
            raise SubstrateCommandError(f"ax exited {proc.returncode}: {msg}")
        return out, False

    async def list_actor_templates(self) -> list[str]:
        return list(self._cfg.actor_templates or (self._cfg.actor_template,))

    async def create_actor(self, actor_name: str, *, actor_template: str) -> None:
        if self._cfg.local_demo_mode:
            return
        if not _ACTOR_NAME_RE.fullmatch(actor_name):
            raise RouterValidationError(f"Invalid actor_name: {actor_name!r}")
        if not _K8S_NAME_RE.fullmatch(actor_template):
            raise RouterValidationError(f"Invalid actor_template: {actor_template!r}")
        commands: list[str] | tuple[str, ...] = self._cfg.ax_task_commands
        env: list[tuple[str, str]] = []
        if not commands and _is_hermes_template(actor_template) and self._cfg.actor_port != 80:
            commands = _default_hermes_commands(self._cfg.hermes_toolsets)
            env = [
                ("HOME", "/workspace"),
                ("HERMES_HOME", "/workspace/.hermes"),
                ("API_SERVER_PORT", str(self._cfg.actor_port)),
            ]
        manifest = render_ax_task_yaml(
            atespace=self._cfg.atespace,
            task_name=actor_name,
            ate_template=actor_template,
            gateway_name=self._cfg.ax_gateway_name,
            commands=commands,
            env=env,
        )
        await self._run_ax(
            [self._cfg.ax_apply_cmd, "-a", self._cfg.atespace, "-f", "-"],
            stdin_text=manifest,
            ignore_exists=True,
        )
        # Always resume (even when the Task already existed) so a crash between create and
        # resume cannot leave the actor idle without a task push; ResumeTask is idempotent.
        await self._run_ax(["resume", "task", actor_name, "-a", self._cfg.atespace])

    async def apply_egress_policy(self, actor_name: str, policy_path: str) -> None:
        # Egress is bound declaratively via spec.gateway on the AX Task.
        return

    async def suspend_actor(self, actor_name: str) -> None:
        if self._cfg.local_demo_mode:
            self.suspended_actors.append(actor_name)
            return
        if not _ACTOR_NAME_RE.fullmatch(actor_name):
            raise RouterValidationError(f"Invalid actor_name: {actor_name!r}")
        await self._run_ax(["suspend", "task", actor_name, "-a", self._cfg.atespace])


class _CaseInsensitiveHeaders:
    def __init__(self, items: list[tuple[str, str]]) -> None:
        self._data: dict[str, str] = {}
        for k, v in items:
            self._data[k.lower()] = v

    def get(self, key: str, default: str | None = None) -> str | None:
        return self._data.get(key.lower(), default)


async def _read_http_head(reader: asyncio.StreamReader, deadline: float) -> tuple[int, _CaseInsensitiveHeaders]:
    async def _readline() -> bytes:
        rem = deadline - time.monotonic()
        if rem <= 0:
            raise asyncio.TimeoutError()
        line = await asyncio.wait_for(reader.readline(), timeout=rem)
        if not line:
            raise ConnectionError("Unexpected EOF reading HTTP response")
        return line

    status_line = (await _readline()).decode("latin-1").rstrip("\r\n")
    parts = status_line.split(" ", 2)
    if len(parts) < 2 or not parts[0].upper().startswith("HTTP/"):
        raise ConnectionError(f"Malformed HTTP status line: {status_line!r}")
    try:
        status = int(parts[1])
    except ValueError as exc:
        raise ConnectionError(f"Invalid HTTP status code: {status_line!r}") from exc
    items: list[tuple[str, str]] = []
    while True:
        line = (await _readline()).decode("latin-1").rstrip("\r\n")
        if not line:
            break
        if ":" in line:
            k, v = line.split(":", 1)
            items.append((k.strip(), v.strip()))
    return status, _CaseInsensitiveHeaders(items)


class _ConnectBodyReader:
    """Minimal StreamReader adapter exposing iter_any() for iter_sse_frames()."""

    def __init__(self, reader: asyncio.StreamReader, headers: _CaseInsensitiveHeaders, deadline: float) -> None:
        self._reader = reader
        self._headers = headers
        self._deadline = deadline

    def _rem(self) -> float:
        rem = self._deadline - time.monotonic()
        if rem <= 0:
            raise asyncio.TimeoutError()
        return rem

    async def iter_any(self) -> AsyncIterator[bytes]:
        te = self._headers.get("transfer-encoding") or ""
        codings = [c.strip().lower() for c in te.split(",") if c.strip()]
        if codings and codings[-1] == "chunked":
            while True:
                line = await asyncio.wait_for(self._reader.readline(), timeout=self._rem())
                if not line:
                    raise ConnectionError("Unexpected EOF in chunked response")
                size_str = line.split(b";", 1)[0].strip()
                try:
                    size = int(size_str, 16)
                except ValueError as exc:
                    raise ConnectionError(f"Invalid chunk size: {size_str!r}") from exc
                if size < 0:
                    raise ConnectionError(f"Invalid chunk size: {size_str!r}")
                if size == 0:
                    while True:
                        trailer = await asyncio.wait_for(self._reader.readline(), timeout=self._rem())
                        if not trailer or trailer in (b"\r\n", b"\n"):
                            break
                    break
                try:
                    data = await asyncio.wait_for(self._reader.readexactly(size), timeout=self._rem())
                    crlf = await asyncio.wait_for(self._reader.readexactly(2), timeout=self._rem())
                except asyncio.IncompleteReadError as exc:
                    raise ConnectionError("Unexpected EOF in chunked response") from exc
                if crlf != b"\r\n":
                    raise ConnectionError(f"Invalid chunk terminator: {crlf!r}")
                yield data
            return
        cl_raw = self._headers.get("content-length")
        if cl_raw is not None:
            try:
                remaining = int(cl_raw)
            except ValueError as exc:
                raise ConnectionError(f"Invalid Content-Length: {cl_raw!r}") from exc
            if remaining < 0:
                raise ConnectionError(f"Invalid Content-Length: {cl_raw!r}")
            while remaining > 0:
                chunk = await asyncio.wait_for(self._reader.read(min(65536, remaining)), timeout=self._rem())
                if not chunk:
                    raise ConnectionError("Unexpected EOF before Content-Length satisfied")
                remaining -= len(chunk)
                yield chunk
            return
        while True:
            chunk = await asyncio.wait_for(self._reader.read(65536), timeout=self._rem())
            if not chunk:
                break
            yield chunk


class _ConnectResponse:
    def __init__(self, status: int, headers: _CaseInsensitiveHeaders, content: _ConnectBodyReader) -> None:
        self.status = status
        self.headers = headers
        self.content = content

    async def read(self) -> bytes:
        buf = bytearray()
        async for chunk in self.content.iter_any():
            buf.extend(chunk)
        return bytes(buf)

    async def text(self) -> str:
        return (await self.read()).decode("utf-8", errors="replace")


class _ConnectPostContext:
    """Async context manager executing POST /v1/chat/completions over an atenet-router HTTP CONNECT tunnel."""

    def __init__(
        self,
        proxy_url: str,
        *,
        actor_name: str,
        actor_port: int,
        atespace: str,
        path: str,
        json_body: dict[str, Any],
        headers: dict[str, str],
        ssl_param: ssl.SSLContext | bool,
        timeout: float,
    ) -> None:
        self._proxy_url = proxy_url
        self._actor_name = actor_name
        self._actor_port = actor_port
        self._atespace = atespace
        self._path = path
        self._json_body = json_body
        self._headers = headers
        self._ssl_param = ssl_param
        self._timeout = timeout
        self._writer: asyncio.StreamWriter | None = None

    async def __aenter__(self) -> _ConnectResponse:
        deadline = time.monotonic() + self._timeout
        parsed = urlsplit(self._proxy_url)
        host = parsed.hostname
        if not host:
            raise RouterValidationError(f"Invalid ROUTER_CONNECT_URL: {self._proxy_url!r}")
        port = parsed.port or (443 if parsed.scheme == "https" else 80)
        ssl_arg: ssl.SSLContext | bool | None = self._ssl_param if parsed.scheme == "https" else None
        open_kwargs: dict[str, Any] = {}
        if ssl_arg:
            open_kwargs["server_hostname"] = host
        rem = deadline - time.monotonic()
        if rem <= 0:
            raise asyncio.TimeoutError()
        reader, writer = await asyncio.wait_for(
            asyncio.open_connection(host, port, ssl=ssl_arg, **open_kwargs),
            timeout=rem,
        )
        self._writer = writer
        try:
            dest = f"{self._actor_name}:{self._actor_port}"
            connect_req = (
                f"CONNECT {dest} HTTP/1.1\r\n"
                f"Host: {dest}\r\n"
                f"ate-target-actor: {self._atespace}/{self._actor_name}\r\n"
                "\r\n"
            ).encode("latin-1")
            writer.write(connect_req)
            await asyncio.wait_for(writer.drain(), timeout=max(0.001, deadline - time.monotonic()))
            connect_status, connect_headers = await _read_http_head(reader, deadline)
            if not (200 <= connect_status < 300):
                return _ConnectResponse(connect_status, connect_headers, _ConnectBodyReader(reader, connect_headers, deadline))

            body_bytes = json.dumps(self._json_body, separators=(",", ":")).encode("utf-8")
            req_lines = [
                f"POST {self._path} HTTP/1.1",
                f"Host: {dest}",
                f"Content-Length: {len(body_bytes)}",
                "Connection: close",  # Close per request to avoid reusing stale CONNECT tunnels across actor suspends.
            ]
            for k, v in self._headers.items():
                if "\r" in k or "\n" in k or "\r" in v or "\n" in v:
                    raise RouterValidationError(f"Invalid header control character in {k!r}")
                if k.lower() in ("host", "content-length", "connection"):
                    continue
                req_lines.append(f"{k}: {v}")
            inner_head = ("\r\n".join(req_lines) + "\r\n\r\n").encode("latin-1")
            writer.write(inner_head + body_bytes)
            await asyncio.wait_for(writer.drain(), timeout=max(0.001, deadline - time.monotonic()))
            status, resp_headers = await _read_http_head(reader, deadline)
            return _ConnectResponse(status, resp_headers, _ConnectBodyReader(reader, resp_headers, deadline))
        except BaseException:
            await self.__aexit__(None, None, None)
            raise

    async def __aexit__(self, _exc_type: Any, _exc: Any, _tb: Any) -> None:
        if self._writer is not None:
            writer = self._writer
            self._writer = None
            try:
                writer.close()
                await asyncio.wait_for(writer.wait_closed(), timeout=5.0)
            except Exception:
                pass


@dataclass
class ActorEntry:
    actor_name: str
    session_id: str
    actor_template: str
    last_active_at: float
    created: bool = False
    state: str = "SUSPENDED"
    inflight: int = 0
    lock: asyncio.Lock = field(default_factory=asyncio.Lock)


class IdleSuspender:
    def __init__(self, router: "SessionRouter") -> None:
        self._router, self._task = router, None

    def start(self) -> None:
        if self._task is None or self._task.done():
            self._task = asyncio.create_task(self._loop(), name="idle-suspender")

    async def stop(self) -> None:
        if self._task and not self._task.done():
            self._task.cancel()
            try:
                await self._task
            except asyncio.CancelledError:
                pass
        self._task = None

    async def _loop(self) -> None:
        while True:
            await asyncio.sleep(self._router.config.idle_poll_interval_seconds)
            try:
                await self.run_once()
            except asyncio.CancelledError:
                raise
            except Exception:
                LOGGER.exception("IdleSuspender sweep failed")

    async def run_once(self, *, now: float | None = None) -> list[str]:
        cur, timeout_s, suspended = (self._router.clock() if now is None else now), self._router.config.idle_timeout_seconds, []
        for entry in list(self._router.actors.values()):
            if not entry.created or entry.state != "RUNNING" or entry.inflight > 0 or (cur - entry.last_active_at) < timeout_s or entry.lock.locked():
                continue
            async with entry.lock:
                chk = self._router.clock() if now is None else now
                if entry.state != "RUNNING" or entry.inflight > 0 or (chk - entry.last_active_at) < timeout_s:
                    continue
                try:
                    await self._router.controller.suspend_actor(entry.actor_name)
                except Exception:
                    LOGGER.exception("Failed to suspend idle actor %s", entry.actor_name)
                    continue
                entry.state = "SUSPENDED"
                suspended.append(entry.actor_name)
        return suspended


class SessionRouter:
    def __init__(self, config: RouterConfig, *, controller: SubstrateController | None = None, clock=time.time) -> None:
        self.config, self.clock = config, clock
        if controller is not None:
            self.controller = controller
        elif config.controller == "ax":
            self.controller = AXController(config)
        else:
            self.controller = SubstrateController(config)
        self.actors: dict[str, ActorEntry] = {}
        self._http: aiohttp.ClientSession | None = None
        self._tls_cache: tuple[Any, ssl.SSLContext] | None = None
        self._tpl_cache: tuple[float, list[str]] | None = None
        self.idle_suspender = IdleSuspender(self)

    @property
    def http(self) -> aiohttp.ClientSession:
        if self._http is None or self._http.closed:
            self._http = aiohttp.ClientSession()
        return self._http

    def _get_ssl_param(self, base_url: str) -> ssl.SSLContext | bool:
        if base_url.startswith("http://"):
            return False
        d = pathlib.Path(self.config.router_cert_dir)
        ca, bundle = d / "router-ca.pem", d / "credential-bundle.pem"
        if not ca.is_file() or not bundle.is_file():
            raise RuntimeError(f"HTTPS atenet-router requires {ca} and {bundle}")
        key = ((ca.stat().st_mtime_ns, ca.stat().st_ino), (bundle.stat().st_mtime_ns, bundle.stat().st_ino))
        if self._tls_cache and self._tls_cache[0] == key:
            return self._tls_cache[1]
        ctx = ssl.create_default_context(cafile=str(ca))
        ctx.minimum_version = ssl.TLSVersion.TLSv1_2
        ctx.load_cert_chain(certfile=str(bundle))
        self._tls_cache = (key, ctx)
        return ctx

    async def discover_templates(self) -> list[str]:
        now = self.clock()
        if self._tpl_cache and (now - self._tpl_cache[0]) < self.config.template_cache_ttl_seconds:
            return list(self._tpl_cache[1])
        raw = await self.controller.list_actor_templates()
        ordered = (
            [t for t in self.config.actor_templates if t in set(raw)]
            if self.config.actor_templates
            else ([self.config.actor_template] if self.config.actor_template in raw else []) + [t for t in sorted(raw) if t != self.config.actor_template]
        )
        self._tpl_cache = (now, ordered)
        return list(ordered)

    def _resolve_session_id(self, request: web.Request, payload: dict[str, Any]) -> str:
        for val in (request.headers.get(self.config.session_id_header), request.headers.get("X-OpenWebUI-Chat-Id"), payload.get("user") if isinstance(payload.get("user"), str) else None):
            if val is not None and str(val).strip():
                tok = str(val).strip()
                if not _HEADER_TOKEN_RE.fullmatch(tok):
                    raise RouterValidationError("Invalid session identifier")
                return tok
        # Generate a fresh per-request session ID rather than hashing messages[:1]
        # so distinct callers sending identical first messages never share a sandbox.
        return f"sess-{uuid.uuid4().hex[:12]}"

    async def handle_root(self, _req: web.Request) -> web.Response:
        return web.json_response({
            "service": "always-on-sandboxed-agent session-router",
            "controller": self.config.controller,
            "mode": "simulator" if self.config.local_demo_mode else "live",
            "simulated": self.config.local_demo_mode,
            "atespace": self.config.atespace,
            "idle_timeout_seconds": self.config.idle_timeout_seconds,
            "actors": {
                name: {"template": e.actor_template, "state": e.state, "inflight": e.inflight}
                for name, e in sorted(self.actors.items())
            },
            "endpoints": ["/healthz", "/readyz", "/v1/models", "/v1/chat/completions"],
        })

    async def handle_healthz(self, _req: web.Request) -> web.Response:
        return web.json_response({"status": "ok"})

    async def handle_readyz(self, _req: web.Request) -> web.Response:
        return web.json_response({"status": "ready"})

    async def handle_list_models(self, _req: web.Request) -> web.Response:
        try:
            templates = await self.discover_templates()
        except Exception as exc:
            return _err(f"ActorTemplate discovery failed: {exc}", 502)
        return web.json_response({"object": "list", "data": [{"id": t, "object": "model", "created": 1700000000, "owned_by": "agent-substrate"} for t in templates]})

    async def handle_chat_completions(self, request: web.Request) -> web.StreamResponse:
        try:
            payload = await request.json()
        except Exception:
            return _err("Invalid JSON body", 400)
        if not isinstance(payload, dict):
            return _err("Request body must be a JSON object", 400)
        messages = payload.get("messages")
        if not isinstance(messages, list) or not messages or not all(isinstance(m, dict) for m in messages):
            return _err("messages must be a non-empty list of objects", 400)
        try:
            session_id = self._resolve_session_id(request, payload)
        except RouterValidationError as exc:
            return _err(str(exc), 400)

        raw_model = payload.get("model")
        if raw_model is None or (isinstance(raw_model, str) and not raw_model.strip()):
            chosen = self.config.actor_template
        elif not isinstance(raw_model, str) or not _K8S_NAME_RE.fullmatch(raw_model.strip()):
            return _err(f"Invalid model/ActorTemplate: {raw_model!r}", 400)
        else:
            chosen = raw_model.strip()

        try:
            allowed = await self.discover_templates()
        except Exception as exc:
            return _err(f"ActorTemplate discovery failed: {exc}", 502)
        if chosen not in allowed:
            return _err(f"Unknown ActorTemplate {chosen!r}; allowed: {allowed}", 400)

        objective = (request.headers.get("x-llm-d-inference-objective") or self.config.inference_objective).strip()
        if not _HEADER_TOKEN_RE.fullmatch(objective):
            return _err("Invalid x-llm-d-inference-objective", 400)
        use_connect = self.config.actor_port != 80
        tls_target_url = self.config.router_connect_base_url if use_connect else self.config.router_base_url
        try:
            api_key = self.config.resolve_hermes_api_key(chosen)
            ssl_param = self._get_ssl_param(tls_target_url)
        except RuntimeError as exc:
            return _err(str(exc), 500)

        actor_name = derive_actor_name(session_id, chosen)
        wants_stream = bool(payload.get("stream"))
        req_body = {"model": self.config.model_name, "messages": messages, "stream": wants_stream}
        headers = {
            "Content-Type": "application/json",
            "ate-target-actor": f"{self.config.atespace}/{actor_name}",
            self.config.session_id_header: session_id,
            "x-llm-d-inference-objective": objective,
        }
        if api_key:
            headers["Authorization"] = f"Bearer {api_key}"
        url = f"{self.config.router_base_url}/v1/chat/completions"
        entry = self.actors.setdefault(actor_name, ActorEntry(actor_name, session_id, chosen, self.clock()))
        try:
            async with entry.lock:
                if not entry.created:
                    await self.controller.create_actor(actor_name, actor_template=chosen)
                    await self.controller.apply_egress_policy(actor_name, self.config.egress_policy_path)
                    entry.created = True
                    if self.config.controller == "ax":
                        # `ax resume task` succeeded, so the sandbox runs: idle suspend must reclaim it even if this turn fails.
                        entry.state = "RUNNING"
                entry.last_active_at = self.clock()
                entry.inflight += 1
        except Exception as exc:
            return _err(f"Actor provisioning failed: {exc}", 502)

        # In AX mode atenet-router also answers 502 while Hermes starts after `ax resume task`.
        retry_statuses = (502, 503, 504) if self.config.controller == "ax" else (503, 504)
        cm, resp, woke_ok = None, None, False
        try:
            deadline = time.monotonic() + self.config.router_timeout_seconds
            for attempt in range(1, self.config.wake_retry_attempts + 1):
                if (rem := deadline - time.monotonic()) <= 0:
                    raise asyncio.TimeoutError()
                if use_connect:
                    pending_cm: Any = _ConnectPostContext(
                        self.config.router_connect_base_url,
                        actor_name=actor_name,
                        actor_port=self.config.actor_port,
                        atespace=self.config.atespace,
                        path="/v1/chat/completions",
                        json_body=req_body,
                        headers=headers,
                        ssl_param=ssl_param,
                        timeout=rem,
                    )
                else:
                    pending_cm = self.http.post(url, json=req_body, headers=headers, ssl=ssl_param, timeout=aiohttp.ClientTimeout(total=rem))
                resp = await pending_cm.__aenter__()
                cm = pending_cm
                if resp.status in retry_statuses and attempt < self.config.wake_retry_attempts:
                    LOGGER.warning("Actor wake HTTP %d for %s/%s (%d/%d); retrying", resp.status, self.config.atespace, actor_name, attempt, self.config.wake_retry_attempts)
                    closing_cm = cm
                    cm, resp = None, None
                    await closing_cm.__aexit__(None, None, None)
                    if (delay := min(self.config.wake_retry_delay_seconds, max(0.0, deadline - time.monotonic()))) > 0:
                        await asyncio.sleep(delay)
                    continue
                break
            assert resp is not None
            if resp.status != 200:
                return _err(f"Actor returned HTTP {resp.status}", 502, detail=(await resp.text())[:500])
            woke_ok = True
            if not wants_stream:
                raw = await resp.read()
                if hdr := resp.headers.get("X-Agent-Turn-Trace"):
                    LOGGER.info("turn trace actor=%s %s", actor_name, hdr[:256])
                ctype = (resp.headers.get("Content-Type") or "application/json").split(";", 1)[0].strip()
                return web.Response(body=raw, status=200, content_type=ctype or "application/json")
            return await self._stream_response(request, resp, actor_name=actor_name, model=chosen, deadline=deadline)
        except asyncio.TimeoutError:
            return _err(f"Actor turn timed out after {self.config.router_timeout_seconds:.0f}s", 504)
        except (ConnectionResetError, aiohttp.ClientConnectionResetError):
            return web.Response(status=499)
        except Exception as exc:
            return _err(f"Upstream actor request failed: {exc}", 502)
        finally:
            try:
                if cm is not None and resp is not None:
                    await cm.__aexit__(None, None, None)
            finally:
                entry.last_active_at = self.clock()
                if woke_ok:
                    entry.state = "RUNNING"
                entry.inflight = max(0, entry.inflight - 1)

    async def _stream_response(
        self, request: web.Request, resp: Any, *, actor_name: str, model: str, deadline: float
    ) -> web.StreamResponse:
        stream = web.StreamResponse(status=200, headers={"Content-Type": "text/event-stream; charset=utf-8", "Cache-Control": "no-store", "X-Accel-Buffering": "no"})
        await stream.prepare(request)
        cid, created = f"chatcmpl-{actor_name}-{int(self.clock() * 1000)}", int(self.clock())

        def _delta(content: str, finish: str | None = None) -> bytes:
            chunk = {"id": cid, "object": "chat.completion.chunk", "created": created, "model": model, "choices": [{"index": 0, "delta": {"content": content} if content else {}, "finish_reason": finish}]}
            return f"data: {json.dumps(chunk, separators=(',', ':'))}\n\n".encode("utf-8")

        try:
            if "text/event-stream" not in (resp.headers.get("Content-Type") or "").lower():
                raw = await resp.text()
                try:
                    text = str(json.loads(raw)["choices"][0]["message"].get("content") or "")
                except Exception:
                    text = raw
                if text:
                    await stream.write(_delta(text))
                await stream.write(_delta("", finish="stop"))
                await stream.write(b"data: [DONE]\n\n")
            else:
                async for evt, data in iter_sse_frames(resp.content, deadline):
                    if evt in ("agent.tool.progress", "hermes.tool.progress"):
                        if md := format_tool_progress_markdown(data):
                            await stream.write(_delta(md))
                    elif evt == "agent.turn.trace":
                        LOGGER.info("turn trace actor=%s %s", actor_name, data[:256])
                    elif evt == "error":
                        LOGGER.warning("upstream SSE error actor=%s: %s", actor_name, data[:256])
                        await stream.write(_delta(f"\n> *Upstream error: {data[:200]}*\n"))
                    elif data.strip() == "[DONE]":
                        break
                    else:
                        sse_frame = "\n".join(f"data: {ln}" for ln in (data.splitlines() or [""])) + "\n\n"
                        await stream.write(sse_frame.encode("utf-8"))
                await stream.write(b"data: [DONE]\n\n")
        except (aiohttp.ClientError, ConnectionError, asyncio.TimeoutError) as exc:
            LOGGER.warning("Actor SSE stream interrupted for %s: %s", actor_name, exc)
        try:
            await stream.write_eof()
        except Exception:
            pass
        return stream

    async def on_startup(self, _app: web.Application) -> None:
        self._http = aiohttp.ClientSession()
        self.idle_suspender.start()

    async def on_cleanup(self, _app: web.Application) -> None:
        await self.idle_suspender.stop()
        if self._http is not None and not self._http.closed:
            await self._http.close()


ROUTER_KEY = web.AppKey("session_router", SessionRouter)


def create_app(config: RouterConfig | None = None, *, controller: SubstrateController | None = None, clock=time.time, start_background_tasks: bool = True) -> web.Application:
    cfg = config or RouterConfig.from_env()
    router = SessionRouter(cfg, controller=controller, clock=clock)
    app = web.Application()
    app[ROUTER_KEY] = router
    app.add_routes([
        web.get("/", router.handle_root),
        web.get("/healthz", router.handle_healthz),
        web.get("/readyz", router.handle_readyz),
        web.get("/v1/models", router.handle_list_models),
        web.post("/v1/chat/completions", router.handle_chat_completions),
    ])
    if start_background_tasks:
        app.on_startup.append(router.on_startup)
    else:
        async def _init_http(_app: web.Application) -> None:
            router._http = aiohttp.ClientSession()
        app.on_startup.append(_init_http)
    app.on_cleanup.append(router.on_cleanup)
    return app


def main() -> None:
    logging.basicConfig(level=os.environ.get("LOG_LEVEL", "INFO").upper(), format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    cfg = RouterConfig.from_env()
    LOGGER.info("Starting session-router on %s:%d (controller=%s, atespace=%s, template=%s, actor_port=%d, local_demo=%s)", cfg.host, cfg.port, cfg.controller, cfg.atespace, cfg.actor_template, cfg.actor_port, cfg.local_demo_mode)
    web.run_app(create_app(cfg), host=cfg.host, port=cfg.port, access_log=None)


if __name__ == "__main__":
    main()
