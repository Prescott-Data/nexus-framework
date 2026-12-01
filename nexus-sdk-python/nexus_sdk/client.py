"""
Nexus SDK Client — unified Python client for the Nexus OAuth Gateway.

Supports all gateway API methods plus MCP-specific token resolution,
caching, and authenticated HTTP session injection.
"""

from __future__ import annotations

import json
import logging
import math
import random
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from typing import Any, Optional

from nexus_sdk.token_cache import TokenCache
from nexus_sdk.types import (
    Account,
    AccountConnection,
    CachedToken,
    DisconnectAccountResult,
    NexusClientOptions,
    NexusError,
    RequestConnectionInput,
    RequestConnectionResponse,
    RetryPolicy,
    RevokeResult,
    TokenResponse,
)

# Default logger writes to stderr — safe for MCP stdio transports
logger = logging.getLogger("nexus_sdk")
if not logger.handlers:
    _handler = logging.StreamHandler(sys.stderr)
    _handler.setFormatter(logging.Formatter("[NexusSDK] %(message)s"))
    logger.addHandler(_handler)
    logger.setLevel(logging.INFO)


class NexusClient:
    """
    Unified Python client for the Nexus OAuth Gateway.

    Provides both standard gateway API methods (request_connection,
    check_connection, get_token, refresh_connection, wait_for_active)
    and MCP-specific features (resolve_token, get_cached_token,
    authenticated_session).

    Example (standard app)::

        client = NexusClient(NexusClientOptions(gateway_url="https://gateway.example.com"))
        conn = client.request_connection(RequestConnectionInput(
            user_id="ws-001", provider_name="github",
            scopes=["repo"], return_url="http://localhost/callback",
        ))
        status = client.wait_for_active(conn.connection_id)
        token = client.get_token_by_connection_id(conn.connection_id)

    Example (MCP server)::

        client = NexusClient(NexusClientOptions(gateway_url="https://gateway.example.com"))
        cache = TokenCache()
        session = client.authenticated_session(cache, "ws-001", "github")
        resp = session.get("https://api.github.com/user/repos")
    """

    def __init__(self, options: NexusClientOptions):
        self._gateway_url = options.gateway_url.rstrip("/")
        self._api_key = options.api_key
        self._timeout = options.timeout
        self._retry = options.retry_policy

    # ─────────────────────────────────────────────
    #  Core HTTP helper with retries
    # ─────────────────────────────────────────────

    def _do_request(
        self,
        method: str,
        url: str,
        body: Optional[dict[str, Any]] = None,
    ) -> dict[str, Any]:
        """Execute an HTTP request with retry logic. Returns parsed JSON."""

        def attempt() -> dict[str, Any]:
            headers = {"Accept": "application/json"}
            if self._api_key:
                headers["X-API-Key"] = self._api_key

            data = None
            if body is not None:
                headers["Content-Type"] = "application/json"
                data = json.dumps(body).encode("utf-8")

            req = urllib.request.Request(url, data=data, headers=headers, method=method)

            try:
                with urllib.request.urlopen(req, timeout=self._timeout) as resp:
                    return json.loads(resp.read().decode("utf-8"))
            except urllib.error.HTTPError as e:
                status = e.code
                resp_body = e.read().decode("utf-8", errors="replace")

                # Classify retryable statuses
                retryable = status in (502, 503, 504)
                if self._retry.retry_on_429 and status == 429:
                    retryable = True

                if not retryable:
                    # Parse structured error if possible
                    try:
                        parsed = json.loads(resp_body)
                        code = parsed.get("error", f"http_{status}")
                        message = parsed.get("message", resp_body)
                    except (json.JSONDecodeError, KeyError):
                        code = f"http_{status}"
                        message = resp_body
                    raise NexusError(code, message, status)

                raise _RetryableError(status)

        last_error: Optional[Exception] = None

        for i in range(self._retry.retries + 1):
            if i > 0:
                logger.info("Attempt %d/%d: %s %s", i + 1, self._retry.retries + 1, method, url)

            try:
                return attempt()
            except _RetryableError as e:
                last_error = e
                if i == self._retry.retries:
                    raise NexusError(
                        "max_retries_exceeded",
                        f"Request failed after {self._retry.retries + 1} attempts: {method} {url}",
                        e.status_code,
                    ) from e

                delay = self._backoff(i)
                logger.info("Retrying in %.1fs: %s", delay, last_error)
                time.sleep(delay)
            except NexusError:
                raise
            except Exception as e:
                raise NexusError("request_failed", str(e)) from e

        # Should never reach here
        raise last_error or NexusError("unexpected", "Unexpected retry loop exit")

    def _backoff(self, attempt_index: int) -> float:
        """Exponential backoff with jitter, capped."""
        capped = min(attempt_index, 10)
        factor = 1 << capped  # 2^attempt
        base = self._retry.min_delay * factor
        bounded = min(base, self._retry.max_delay)
        jitter = 0.2 + random.random() * 0.6  # 0.2..0.8
        return bounded * jitter

    # ─────────────────────────────────────────────
    #  Gateway API Methods
    # ─────────────────────────────────────────────

    def request_connection(self, inp: RequestConnectionInput) -> RequestConnectionResponse:
        """
        Initiate an OAuth connection request.

        Wraps POST /v1/request-connection
        """
        payload = {
            "user_id": inp.user_id,
            "provider_name": inp.provider_name,
            "scopes": inp.scopes,
            "return_url": inp.return_url,
        }
        if inp.metadata:
            payload["metadata"] = inp.metadata
        if inp.prompt and inp.prompt.strip():
            payload["prompt"] = inp.prompt.strip()
        if inp.account_id and inp.account_id.strip():
            payload["account_id"] = inp.account_id.strip()

        data = self._do_request("POST", f"{self._gateway_url}/v1/request-connection", payload)

        return RequestConnectionResponse(
            auth_url=data["authUrl"],
            connection_id=data["connection_id"],
            state=data.get("state"),
            scopes=data.get("scopes"),
            provider_id=data.get("provider_id"),
        )

    def check_connection(self, connection_id: str) -> str:
        """
        Check the status of a connection.

        Wraps GET /v1/check-connection/{connection_id}

        Returns: Status string (e.g., "active", "pending", "failed").
        """
        if not connection_id.strip():
            raise NexusError("invalid_input", "connection_id must not be empty")

        cid = urllib.parse.quote(connection_id, safe="")
        data = self._do_request("GET", f"{self._gateway_url}/v1/check-connection/{cid}")
        return data["status"]

    def get_token_by_connection_id(self, connection_id: str) -> TokenResponse:
        """
        Retrieve a token by connection ID.

        Wraps GET /v1/token/{connection_id}
        """
        if not connection_id.strip():
            raise NexusError("invalid_input", "connection_id must not be empty")

        cid = urllib.parse.quote(connection_id, safe="")
        raw = self._do_request("GET", f"{self._gateway_url}/v1/token/{cid}")
        return self._parse_token_response(raw)

    def refresh_connection(self, connection_id: str) -> TokenResponse:
        """
        Force a token refresh for a connection.

        Wraps POST /v1/refresh/{connection_id}
        """
        if not connection_id.strip():
            raise NexusError("invalid_input", "connection_id must not be empty")

        cid = urllib.parse.quote(connection_id, safe="")
        raw = self._do_request("POST", f"{self._gateway_url}/v1/refresh/{cid}")
        return self._parse_token_response(raw)

    def revoke_connection(
        self,
        connection_id: str,
        workspace_id: Optional[str] = None,
        reason: Optional[str] = None,
    ) -> RevokeResult:
        """
        Permanently revoke a connection.

        Wraps DELETE /v1/connections/{connection_id}

        The stored credential is always destroyed inside Nexus. Check
        ``provider_revoked`` on the result to tell whether the token was also
        invalidated at the provider — not every provider supports RFC 7009
        revocation, and the upstream call is best-effort.

        The operation is idempotent, so retrying after a timeout is safe.

        :param connection_id: The connection to revoke.
        :param workspace_id: When supplied, must match the connection's
            workspace; otherwise the call returns 404.
        :param reason: Free-text reason recorded in the audit log.
        """
        if not connection_id.strip():
            raise NexusError("invalid_input", "connection_id must not be empty")

        cid = urllib.parse.quote(connection_id, safe="")
        params = {}
        if workspace_id and workspace_id.strip():
            params["workspace_id"] = workspace_id
        if reason and reason.strip():
            params["reason"] = reason

        url = f"{self._gateway_url}/v1/connections/{cid}"
        if params:
            url += "?" + urllib.parse.urlencode(params)

        raw = self._do_request("DELETE", url)
        return self._parse_revoke_result(raw, connection_id)

    def wait_for_active(
        self,
        connection_id: str,
        interval: float = 1.5,
        timeout: float = 300.0,
    ) -> str:
        """
        Poll check_connection until the status is "active" or "failed".

        Args:
            connection_id: The connection ID to poll.
            interval: Polling interval in seconds.
            timeout: Maximum time to wait in seconds.

        Returns: Terminal status ("active" or "failed").
        """
        deadline = time.time() + timeout
        while True:
            status = self.check_connection(connection_id)
            if status in ("active", "failed"):
                return status
            if time.time() >= deadline:
                raise NexusError("timeout", f"wait_for_active timed out after {timeout}s")
            time.sleep(interval)

    # ─────────────────────────────────────────────
    #  MCP Token Resolution
    # ─────────────────────────────────────────────

    def resolve_token(self, workspace_id: str, provider: str, account: Optional[str] = None) -> CachedToken:
        """
        Resolve a token from the gateway using workspace ID + provider name.

        This is the primary method used by MCP servers for dynamic auth.
        Wraps GET /v1/resolve?workspace_id=...&provider_name=...[&account=...]

        :param account: One of the workspace's accounts with the provider: its
            account id, external id or exact label. Omit for the default account.
        """
        logger.info("Resolving token for workspace=%s provider=%s%s", workspace_id, provider,
                    " (named account)" if account else "")

        query = {"workspace_id": workspace_id, "provider_name": provider}
        if account and account.strip():
            query["account"] = account.strip()
        params = urllib.parse.urlencode(query)
        data = self._do_request("GET", f"{self._gateway_url}/v1/resolve?{params}")

        credentials = data.get("credentials", {})
        if not credentials:
            raise NexusError("invalid_response", "Missing credentials in gateway response")

        # Determine auth injection strategy from broker response
        header_name = "Authorization"
        value_prefix = "Bearer "
        token_type = "Bearer"
        strategy = data.get("strategy", {})
        strategy_config = strategy.get("config", {}) if isinstance(strategy, dict) else {}

        if strategy.get("type") == "header" and strategy_config:
            # Non-OAuth strategy: broker specifies which header and prefix to use
            if strategy_config.get("header_name"):
                header_name = str(strategy_config["header_name"])
            vp = strategy_config.get("value_prefix")
            if vp is not None:
                # Explicit prefix from broker — may be empty for raw API keys
                value_prefix = str(vp)
                token_type = value_prefix.strip() or header_name
        elif credentials.get("token_type"):
            token_type = str(credentials["token_type"])
            # Normalize Bearer casing per RFC 6750
            if token_type.lower() == "bearer":
                value_prefix = "Bearer "
            else:
                value_prefix = token_type + " "

        # Extract access token
        access_token = credentials.get("access_token") or data.get("access_token")
        if not access_token and strategy_config.get("credential_field"):
            access_token = credentials.get(strategy_config["credential_field"])

        if not access_token:
            raise NexusError("invalid_credentials", "Could not locate access token in response")

        # Parse expiration — conservative 5-minute default
        expires_at = time.time() + 300  # 5 minutes
        raw_expires_at = credentials.get("expires_at")
        if raw_expires_at is None:
            raw_expires_at = data.get("expires_at")

        if raw_expires_at is not None:
            try:
                if isinstance(raw_expires_at, (int, float)) and not isinstance(raw_expires_at, bool):
                    parsed_expires_at = float(raw_expires_at)
                else:
                    raw_expires_at_str = str(raw_expires_at).strip()
                    if not raw_expires_at_str:
                        raise ValueError("empty expires_at")

                    try:
                        parsed_expires_at = float(raw_expires_at_str)
                    except ValueError:
                        dt = datetime.fromisoformat(raw_expires_at_str.replace("Z", "+00:00"))
                        if dt.tzinfo is None:
                            dt = dt.replace(tzinfo=timezone.utc)
                        parsed_expires_at = dt.timestamp()

                if not math.isfinite(parsed_expires_at):
                    raise ValueError("non-finite expires_at")

                # Heuristic: values larger than 1e12 are almost certainly epoch milliseconds.
                if parsed_expires_at > 1e12:
                    parsed_expires_at /= 1000.0

                expires_at = parsed_expires_at
            except (ValueError, TypeError, OverflowError):
                logger.warning(
                    "Could not parse expires_at=%r for workspace=%s provider=%s, using 5-minute fallback",
                    raw_expires_at, workspace_id, provider,
                )
        else:
            logger.warning(
                "No expires_at for workspace=%s provider=%s, using 5-minute fallback",
                workspace_id, provider,
            )

        return CachedToken(
            access_token=str(access_token),
            token_type=token_type,
            expires_at=expires_at,
            header_name=header_name,
            value_prefix=value_prefix,
        )

    def get_cached_token(
        self,
        cache: TokenCache,
        workspace_id: str,
        provider: str,
        account: Optional[str] = None,
    ) -> CachedToken:
        """
        Retrieve a token from cache, or fetch a fresh one via resolve_token.

        This is the high-level method that MCP servers should use. Each account
        is cached on its own.
        """
        named = account.strip() if account and account.strip() else None
        cached = cache.get(workspace_id, provider, named)
        if cached is not None:
            logger.info("Using cached token for workspace=%s provider=%s", workspace_id, provider)
            return cached

        token = self.resolve_token(workspace_id, provider, named)
        cache.set(workspace_id, provider, token, named)
        return token

    def clear_token(self, cache: TokenCache, workspace_id: str, provider: str, account: Optional[str] = None) -> None:
        """Clear a cached token, forcing the next call to fetch fresh."""
        cache.delete(workspace_id, provider, account.strip() if account and account.strip() else None)

    # ─────────────────────────────────────────────
    #  Accounts (several per provider)
    # ─────────────────────────────────────────────

    def list_accounts(self, workspace_id: str, provider: Optional[str] = None) -> list[Account]:
        """
        List the workspace's accounts, default first per provider, each with
        its active connection. Wraps GET /v1/accounts.
        """
        if not workspace_id.strip():
            raise NexusError("invalid_input", "workspace_id must not be empty")
        query = {"workspace_id": workspace_id}
        if provider and provider.strip():
            query["provider_name"] = provider.strip()
        raw = self._do_request("GET", f"{self._gateway_url}/v1/accounts?{urllib.parse.urlencode(query)}")
        return [self._parse_account(a) for a in raw.get("accounts") or []]

    def set_default_account(self, account_id: str, workspace_id: Optional[str] = None) -> Account:
        """
        Make the account the default for its provider: resolve returns it when
        no account is named. Wraps PATCH /v1/accounts/{account_id}.
        """
        return self._update_account(account_id, {"is_default": True}, workspace_id)

    def rename_account(self, account_id: str, label: str, workspace_id: Optional[str] = None) -> Account:
        """Change what a person reads for the account. Wraps PATCH /v1/accounts/{account_id}."""
        return self._update_account(account_id, {"label": label}, workspace_id)

    def disconnect_account(
        self,
        account_id: str,
        workspace_id: Optional[str] = None,
        reason: Optional[str] = None,
    ) -> DisconnectAccountResult:
        """
        Disconnect the account: each of its connections is revoked (credential
        destroyed, agent sessions closed, the provider told where it supports
        it), then the account. Idempotent. Wraps DELETE /v1/accounts/{account_id}.
        """
        if not account_id.strip():
            raise NexusError("invalid_input", "account_id must not be empty")
        params = {}
        if workspace_id and workspace_id.strip():
            params["workspace_id"] = workspace_id
        if reason and reason.strip():
            params["reason"] = reason
        url = f"{self._gateway_url}/v1/accounts/{urllib.parse.quote(account_id, safe='')}"
        if params:
            url += "?" + urllib.parse.urlencode(params)
        raw = self._do_request("DELETE", url)
        return DisconnectAccountResult(
            account_id=str(raw.get("account_id", account_id)),
            already_revoked=bool(raw.get("already_revoked", False)),
            was_default=bool(raw.get("was_default", False)),
            connections=[self._parse_revoke_result(c) for c in raw.get("connections") or []],
        )

    def _update_account(self, account_id: str, change: dict[str, Any], workspace_id: Optional[str]) -> Account:
        if not account_id.strip():
            raise NexusError("invalid_input", "account_id must not be empty")
        body = dict(change)
        if workspace_id and workspace_id.strip():
            body["workspace_id"] = workspace_id
        raw = self._do_request(
            "PATCH", f"{self._gateway_url}/v1/accounts/{urllib.parse.quote(account_id, safe='')}", body)
        return self._parse_account(raw)

    @staticmethod
    def _parse_account(raw: dict[str, Any]) -> Account:
        conn = raw.get("connection")
        return Account(
            id=str(raw.get("id", "")),
            provider_name=str(raw.get("provider_name", "")),
            provider_id=str(raw.get("provider_id", "")),
            external_id=raw.get("external_id"),
            label=raw.get("label"),
            is_default=bool(raw.get("is_default", False)),
            created_at=str(raw.get("created_at", "")),
            connection=AccountConnection(
                id=str(conn.get("id", "")),
                status=str(conn.get("status", "")),
                scopes=[str(x) for x in conn.get("scopes") or []],
                health_status=str(conn.get("health_status", "")),
                updated_at=str(conn.get("updated_at", "")),
            ) if isinstance(conn, dict) else None,
        )

    @staticmethod
    def _parse_revoke_result(raw: dict[str, Any], connection_id: str = "") -> RevokeResult:
        return RevokeResult(
            connection_id=str(raw.get("connection_id", connection_id)),
            status=str(raw.get("status", "revoked")),
            provider_name=str(raw.get("provider_name", "")),
            revoked_at=str(raw.get("revoked_at", "")),
            already_revoked=bool(raw.get("already_revoked", False)),
            token_deleted=bool(raw.get("token_deleted", False)),
            sessions_closed=int(raw.get("sessions_closed", 0) or 0),
            provider_revoked=bool(raw.get("provider_revoked", False)),
            provider_revocation_error=raw.get("provider_revocation_error") or None,
        )

    # ─────────────────────────────────────────────
    #  Authenticated HTTP (Python equivalent of createFetcher)
    # ─────────────────────────────────────────────

    def authenticated_fetch(
        self,
        cache: TokenCache,
        workspace_id: str,
        provider: str,
        url: str,
        *,
        method: str = "GET",
        headers: Optional[dict[str, str]] = None,
        data: Optional[bytes] = None,
        account: Optional[str] = None,
    ) -> tuple[int, dict[str, str], bytes]:
        """
        Make an HTTP request with Nexus auth headers automatically injected.

        Returns a tuple of (status_code, response_headers, response_body).

        This is the zero-dependency equivalent of createFetcher (TypeScript)
        and AuthenticatedHTTPClient (Go).
        """
        token = self.get_cached_token(cache, workspace_id, provider, account)

        req_headers = dict(headers or {})

        # Use header name and prefix from the resolved strategy.
        # For OAuth2: Authorization: Bearer <token>
        # For API key: X-API-Key: <token>  (value_prefix is empty)
        # For custom:  X-Custom: prefix <token>
        req_headers[token.header_name] = f"{token.value_prefix}{token.access_token}"

        logger.info("Fetcher → %s %s", method, url)

        req = urllib.request.Request(url, data=data, headers=req_headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self._timeout) as resp:
                return resp.status, dict(resp.headers), resp.read()
        except urllib.error.HTTPError as e:
            return e.code, dict(e.headers), e.read()

    # ─────────────────────────────────────────────
    #  Internal helpers
    # ─────────────────────────────────────────────

    @staticmethod
    def _parse_token_response(raw: dict[str, Any]) -> TokenResponse:
        creds = raw.get("credentials", {})
        return TokenResponse(
            access_token=raw.get("access_token") or creds.get("access_token", ""),
            token_type=raw.get("token_type") or creds.get("token_type"),
            expires_in=raw.get("expires_in"),
            expires_at=raw.get("expires_at") or creds.get("expires_at"),
            scope=raw.get("scope"),
            id_token=raw.get("id_token") or creds.get("id_token"),
            refresh_token=raw.get("refresh_token") or creds.get("refresh_token"),
            provider=raw.get("provider"),
            strategy=raw.get("strategy"),
            credentials=creds or None,
            raw=raw,
        )


class _RetryableError(Exception):
    """Internal sentinel for the retry loop."""

    def __init__(self, status_code: int):
        super().__init__(f"Retryable HTTP {status_code}")
        self.status_code = status_code
