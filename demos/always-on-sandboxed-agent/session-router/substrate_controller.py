# SPDX-License-Identifier: Apache-2.0
"""Agent Substrate (`kubectl ate`) sandbox controller for session-router."""

from __future__ import annotations

import asyncio
from collections.abc import Mapping
from dataclasses import dataclass
import json
import os
import pathlib

from server import (
    _ACTOR_NAME_RE,
    _K8S_NAME_RE,
    ActorController,
    RouterConfig,
    RouterValidationError,
    SubstrateCommandError,
)


@dataclass(frozen=True)
class SubstrateConfig:
    """Agent Substrate CLI connection settings."""

    ate_api_endpoint: str = ""
    ate_token_file: str = "/var/run/ate/token"

    @classmethod
    def from_env(cls, env: Mapping[str, str] | None = None) -> "SubstrateConfig":
        src = os.environ if env is None else env
        return cls(
            ate_api_endpoint=src.get("ATE_API_ENDPOINT", "").strip(),
            ate_token_file=src.get("ATE_TOKEN_FILE", "/var/run/ate/token").strip(),
        )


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


class SubstrateController(ActorController):
    """Manages Agent Substrate ActorTemplate discovery and actor lifecycle."""

    retry_statuses: tuple[int, ...] = (503, 504)
    starts_running_on_create: bool = False

    def __init__(
        self,
        config: RouterConfig,
        *,
        sub_config: SubstrateConfig | None = None,
        command_timeout: float = 30.0,
    ) -> None:
        super().__init__(config, command_timeout=command_timeout)
        self._sub_cfg = sub_config if sub_config is not None else SubstrateConfig()

    async def _run(self, subargs: list[str], *, ignore_exists: bool = False) -> str:
        argv = ["kubectl", "ate"]
        if self._sub_cfg.ate_api_endpoint:
            argv.extend(["--endpoint", self._sub_cfg.ate_api_endpoint])
        if self._sub_cfg.ate_token_file and (tp := pathlib.Path(self._sub_cfg.ate_token_file)).is_file():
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
