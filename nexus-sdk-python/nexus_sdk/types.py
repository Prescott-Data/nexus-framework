"""Type definitions for the Nexus Python SDK."""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Optional


@dataclass
class RetryPolicy:
    """Configures retry behavior for HTTP requests."""

    retries: int = 0
    """Total retry attempts (excluding the initial request)."""

    min_delay: float = 0.2
    """Base delay in seconds for exponential backoff."""

    max_delay: float = 2.0
    """Maximum delay cap in seconds."""

    retry_on_429: bool = False
    """Whether to also retry on HTTP 429 (Too Many Requests)."""


@dataclass
class NexusClientOptions:
    """Configuration for the NexusClient."""

    gateway_url: str
    """Base URL of the Nexus Gateway."""

    api_key: str = ""
    """Optional API key for authenticating with the Nexus Gateway."""

    retry_policy: RetryPolicy = field(default_factory=RetryPolicy)
    """Optional retry policy for HTTP requests."""

    timeout: float = 30.0
    """HTTP request timeout in seconds."""


@dataclass
class RequestConnectionInput:
    """Input for initiating an OAuth connection request."""

    user_id: str
    """The workspace/tenant ID requesting the connection."""

    provider_name: str
    """The Nexus provider name (e.g., 'github', 'slack')."""

    scopes: list[str]
    """OAuth scopes to request."""

    return_url: str
    """URL to redirect the user back to after the OAuth flow completes."""

    metadata: Optional[dict[str, Any]] = None
    """Optional arbitrary metadata to attach to the connection request."""

    prompt: Optional[str] = None
    """OIDC prompt values; 'select_account' shows the provider's account chooser."""

    account_id: Optional[str] = None
    """Reconnect one of the workspace's accounts with the provider. The grant goes
    to whichever account the person picks; the return URL's account_id says which."""


@dataclass
class RequestConnectionResponse:
    """Response from a connection request."""

    auth_url: str
    """The URL to redirect the user to for OAuth consent."""

    connection_id: str
    """Unique ID for the pending connection."""

    state: Optional[str] = None
    """The OAuth state parameter."""

    scopes: Optional[list[str]] = None
    """Scopes granted by the connection."""

    provider_id: Optional[str] = None
    """The internal Nexus provider ID."""


@dataclass
class TokenResponse:
    """Full token response from the broker."""

    access_token: str
    """The OAuth access token."""

    token_type: Optional[str] = None
    """Token type (e.g., 'Bearer')."""

    expires_in: Optional[int] = None
    """Seconds until the token expires."""

    expires_at: Optional[str] = None
    """ISO 8601 timestamp when the token expires."""

    scope: Optional[str] = None
    """Scopes granted (space-separated)."""

    id_token: Optional[str] = None
    """OIDC ID token, if present."""

    # Deprecated since 0.6.8: the broker never returns the refresh token (it is the
    # master secret and stays in its vault). Always None from current brokers.
    refresh_token: Optional[str] = None
    """Refresh token, if present. Deprecated: always None from brokers 0.6.8 and later."""

    provider: Optional[str] = None
    """Provider name."""

    strategy: Optional[dict[str, Any]] = None
    """Authentication strategy metadata."""

    credentials: Optional[dict[str, Any]] = None
    """Full credentials payload from the broker."""

    raw: Optional[dict[str, Any]] = None
    """Raw JSON response."""


@dataclass
class RevokeResult:
    """Outcome of a connection revocation."""

    connection_id: str
    """The connection that was revoked."""

    status: str = "revoked"
    """Always 'revoked' — the terminal state of a connection."""

    provider_name: str = ""
    """Provider the connection belonged to."""

    revoked_at: str = ""
    """ISO 8601 timestamp of the revocation."""

    already_revoked: bool = False
    """True when an earlier request had already revoked this connection."""

    token_deleted: bool = False
    """True when Nexus destroyed its stored copy of the credential."""

    sessions_closed: int = 0
    """How many open agent sessions were closed by the revocation."""

    provider_revoked: bool = False
    """
    True only when the provider accepted an RFC 7009 revocation. When False the
    credential is gone from Nexus but may remain valid at the provider until it
    expires — treat that as an incomplete revocation.
    """

    provider_revocation_error: Optional[str] = None
    """Why upstream revocation did not happen, or only partly happened."""


@dataclass
class AccountConnection:
    """An account's active connection, as listed with it."""

    id: str
    status: str = ""
    scopes: list[str] = field(default_factory=list)
    health_status: str = ""
    updated_at: str = ""


@dataclass
class Account:
    """A workspace's account with a provider. Never carries a credential."""

    id: str
    provider_name: str = ""
    provider_id: str = ""
    external_id: Optional[str] = None
    """The provider's stable id for the account, when the broker knows it."""
    label: Optional[str] = None
    """What a person reads, usually an email address or handle."""
    is_default: bool = False
    """Resolve returns this account when none is named."""
    created_at: str = ""
    connection: Optional[AccountConnection] = None
    """The account's active connection, if it has one."""


@dataclass
class DisconnectAccountResult:
    """What disconnecting an account did, connection by connection."""

    account_id: str
    already_revoked: bool = False
    was_default: bool = False
    connections: list[RevokeResult] = field(default_factory=list)


@dataclass
class CachedToken:
    """A resolved token with its expiration metadata."""

    access_token: str
    """The raw access token / credential value."""

    token_type: str
    """Token type (e.g., 'Bearer'). May be empty for non-OAuth strategies."""

    expires_at: float
    """Epoch timestamp (seconds) when the token expires."""

    header_name: str = "Authorization"
    """HTTP header name to use (e.g., 'Authorization', 'X-API-Key')."""

    value_prefix: str = "Bearer "
    """Value prefix before the token (e.g., 'Bearer '). Empty for raw API keys."""


class NexusError(Exception):
    """Structured error from the Nexus Gateway."""

    def __init__(self, code: str, message: str, status_code: Optional[int] = None):
        super().__init__(f"{code}: {message}")
        self.code = code
        self.message = message
        self.status_code = status_code
