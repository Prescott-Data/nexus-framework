# Provider Registration Guide

> **Note:** All examples in this guide use the default local development URLs from `docker compose up`:
> - **Gateway:** `http://localhost:8090`
> - **Broker:** `http://localhost:8080`
>
> In production, substitute your own deployed URLs (e.g., `https://nexus-gateway.example.com`).

## 1. Core Concepts

### What is a Provider?
A **Provider** is any external service (e.g., Google, Slack, Airtable) that the Nexus platform connects to on behalf of a user.

### Types of Providers
We support two primary authentication models:
1.  **OAuth2 (`oauth2`)**: Standard Redirection Flow (Google, GitHub).
2.  **Static Credentials**: Manual entry of API Keys (`api_key`), User/Pass (`basic_auth`), or AWS Keys (`aws_sigv4`).

---

## 2. OAuth2 Providers (`oauth2`)

### Step 1: Provider Console Setup
Before touching Nexus, you must create an "App" in the Provider's Developer Portal.

> **Tip:** Search Google for `[Provider Name] OAuth2 endpoints`.
> You need two URLs:
> 1.  **Auth URL:** e.g., `https://provider.com/oauth/authorize`
> 2.  **Token URL:** e.g., `https://provider.com/oauth/token`
>
> **OIDC Discovery (Self-Configuring):**
> If the provider supports OIDC (e.g., Google, Okta, Microsoft), you can often just provide the **Issuer URL** (e.g., `https://accounts.google.com`) as the `auth_url` and include `openid` in the scopes. The system will automatically find the correct endpoints via `/.well-known/openid-configuration`.

1.  **Create App:** Look for "OAuth Apps", "Integrations", or "API Credentials".
2.  **Configure Redirect URI:**
    *   This is CRITICAL. It must match exactly.
    *   **Value:** `http://localhost:8080/auth/callback`
3.  **Compliance Fields:**
    *   Most providers will strictly limit your app (making it "Development Mode" only) until you fill these out:
    *   **App Name:** `Your App Name`
    *   **App Logo:** (Your company logo)
    *   **Website URL:** `https://your-company.com/`
    *   **Privacy Policy URL:** `https://your-company.com/privacy`
    *   **Terms of Service URL:** `https://your-company.com/terms`
    *   **Support Email:** `support@your-company.com`
4.  **Credentials:**
    *   Locate the **Client ID** and **Client Secret**.
    *   Copy them securely.

### Step 2: Registration Command
Use this template to register the provider in Nexus.

```bash
GATEWAY_URL="http://localhost:8090"

jq -n '{
  profile: {
    name: "[provider-slug]",
    auth_type: "oauth2",
    auth_url: "[auth_url]",     # Or Issuer URL for OIDC
    token_url: "[token_url]",   # Optional if Issuer provided
    client_id: "<your_client_id>",
    client_secret: "<your_client_secret>",
    scopes: [
      "scope1", "scope2"
    ],
    api_base_url: "[api_base_url]",
    user_info_endpoint: "[user_info_endpoint]"
    # auth_header: "client_secret_basic" # Uncomment if Basic Auth required (e.g. Twitter)
  }
}' | curl -s -X POST "$GATEWAY_URL/v1/providers" \
     -H "Content-Type: application/json" \
     -d @- | jq .
```

### Providers whose accounts each live at their own address

Some providers serve each account at its own address: a Salesforce org at its instance host, a QuickBooks company under its realm id, an Atlassian site under its cloud id. For these, `api_base_url` is a template over facts the Broker records with the credential at sign-in:

| Provider | `api_base_url` | `params.location` |
|---|---|---|
| Salesforce | `{instance_url}/services/data/v59.0` | none: the token response carries `instance_url` |
| QuickBooks Online | `https://quickbooks.api.intuit.com/v3/company/{realmId}` | `{"realmId": {"from": "callback"}}` |
| Jira (Atlassian) | `https://api.atlassian.com/ex/jira/{cloudId}` | `{"cloudId": {"from": "lookup", "url": "https://api.atlassian.com/oauth/token/accessible-resources", "path": "id"}}` |
| Xero | `https://api.xero.com/api.xro/2.0` | `{"tenantId": {"from": "lookup", "url": "https://api.xero.com/connections", "path": "tenantId"}}` |

- `callback` reads the value from the provider's redirect back to the Broker (query parameter `param`, which defaults to the field name).
- `lookup` makes one GET with the new credential. The answer is either the account itself or a list of the accounts the credential reaches. A list must hold exactly one account; the Broker never picks one of several.
- A fact never replaces a field the token response already set, and it survives token refreshes.
- A placeholder that opens the template must hold an absolute `http(s)` URL. Any other placeholder is escaped as one path segment.
- A connection whose template cannot be filled is marked as needing attention. Its token fetch answers `409 attention_required` and names the missing fact, so callers ask the person to reconnect, as they do for any connection needing attention. A half-filled address is never handed out.
- The facts are returned with the token, at the top level and in `credentials`. For example, Xero's API expects `tenantId` in the `Xero-tenant-id` header.

### Step 3: Verification
Generate a connection URL to test the flow.

```bash
curl -s -X POST "$GATEWAY_URL/v1/request-connection" \
  -H "Content-Type: application/json" \
  -d '{
    "user_id": "test-user-001",
    "provider_name": "[provider-slug]",
    "scopes": ["scope1", "scope2"],
    "return_url": "http://localhost:3000/callback" 
    # ^ Client App URL. httpbin.org is used to visualize the success params.
  }' | jq .
```
*Action:* Copy the `authUrl` from the response, paste in browser, login, and verify redirect to your app.

---

## 3. Non-OAuth Providers (API Key / Static)

These providers do not require a Console App. You define a **Schema** for the form fields.

> **Validation is required.** For `api_key` and `basic_auth` the Broker verifies the credential against `{api_base_url}{user_info_endpoint}` before activating the connection. Both fields are **required** — omit them and capture fails closed with `provider_not_validatable`. Pick a `user_info_endpoint` that returns `401`/`403` for a bad key.

### Option A: API Key (`api_key`)
*Single token field.*

```bash
GATEWAY_URL="http://localhost:8090"

jq -n '{
  profile: {
    name: "[slug]-api",
    auth_type: "api_key",
    api_base_url: "https://api.example.com",
    user_info_endpoint: "/me",
    # auth_header: "X-API-Key",   # Optional. Defaults to "Authorization: Bearer <key>"
    params: {
      credential_schema: {
        type: "object",
        required: ["api_key"],
        properties: {
          api_key: { type: "string", title: "Personal Access Token" }
        }
      }
    }
  }
}' | curl -s -X POST "$GATEWAY_URL/v1/providers" \
     -H "Content-Type: application/json" \
     -d @- | jq .
```

### Option B: Basic Auth (`basic_auth`)
*Username and Password.*

```bash
GATEWAY_URL="http://localhost:8090"

jq -n '{
  profile: {
    name: "[slug]-basic",
    auth_type: "basic_auth",
    api_base_url: "https://api.example.com",
    user_info_endpoint: "/me",
    params: {
      credential_schema: {
        type: "object",
        required: ["username", "password"],
        properties: {
          username: { type: "string", title: "Username" },
          password: { type: "string", title: "Password", format: "password" }
        }
      }
    }
  }
}' | curl -s -X POST "$GATEWAY_URL/v1/providers" \
     -H "Content-Type: application/json" \
     -d @- | jq .
```

### Option C: AWS SigV4 (`aws_sigv4`)
*AWS Access Key & Secret Key.*

```bash
GATEWAY_URL="http://localhost:8090"

jq -n '{
  profile: {
    name: "[slug]-aws",
    auth_type: "aws_sigv4",
    params: {
      service: "execute-api",
      region: "us-east-1",
      credential_schema: {
        type: "object",
        required: ["access_key", "secret_key"],
        properties: {
          access_key: { type: "string", title: "AWS Access Key ID" },
          secret_key: { type: "string", title: "AWS Secret Access Key" }
        }
      }
    }
  }
}' | curl -s -X POST "$GATEWAY_URL/v1/providers" \
     -H "Content-Type: application/json" \
     -d @- | jq .
```

### Option D: Query Param (`query_param`)
*API Key injected into URL query string.*

```bash
GATEWAY_URL="http://localhost:8090"

jq -n '{
  profile: {
    name: "[slug]-query",
    auth_type: "query_param",
    params: {
      param_name: "api_token",
      credential_schema: {
        type: "object",
        required: ["api_key"],
        properties: {
          api_key: { type: "string", title: "API Token" }
        }
      }
    }
  }
}' | curl -s -X POST "$GATEWAY_URL/v1/providers" \
     -H "Content-Type: application/json" \
     -d @- | jq .
```

### Option E: HMAC Signature (`hmac_payload`)
*Request signing with a secret.*

```bash
GATEWAY_URL="http://localhost:8090"

jq -n '{
  profile: {
    name: "[slug]-hmac",
    auth_type: "hmac_payload",
    params: {
      header_name: "X-Signature",
      algo: "sha256",
      encoding: "hex",
      credential_schema: {
        type: "object",
        required: ["api_secret"],
        properties: {
          api_secret: { type: "string", title: "Signing Secret" }
        }
      }
    }
  }
}' | curl -s -X POST "$GATEWAY_URL/v1/providers" \
     -H "Content-Type: application/json" \
     -d @- | jq .
```

---

```

### Step 2: Verification (API Flow)
Non-OAuth providers do not use a browser redirect. You must verify them via API.

1.  **Get Schema URL (`/v1/request-connection`):**
    ```bash
    PROVIDER_ID="<provider_id>" # from registration response
    AUTH_URL=$(curl -s -X POST "$GATEWAY_URL/v1/request-connection" \
      -H "Content-Type: application/json" \
      -d '{
        "user_id": "test-user-123",
        "provider_id": "'$PROVIDER_ID'",
        "return_url": "http://localhost:3000/callback"
      }' | jq -r .authUrl)
    ```

2.  **Submit Credentials (`/auth/capture-credential`):**
    Extract `state` from the URL and submit the API Key. 
    *Note: This request hits the Broker directly as defined in the `authUrl`.*
    ```bash
    BROKER_URL="http://localhost:8080"
    STATE=$(echo "$AUTH_URL" | grep -o 'state=[^&]*' | cut -d= -f2)
    
    curl -v -X POST "$BROKER_URL/auth/capture-credential" \
      -H "Content-Type: application/json" \
      -d '{
        "state": "'$STATE'",
        "credentials": {
          "api_key": "test-token-123" # Must match schema property name
        }
      }'
    ```
    *Action:* Verify you get a `302 Found` redirect to your `return_url`.

---

## 4. Updates & Maintenance (Surgical Edits)

Do **NOT** delete and re-create a provider just to change a secret or scope. This breaks existing connections.
Use `PATCH` to update specific fields.

**1. Find Provider ID:**
```bash
# Finds the ID for provider "[slug]"
curl -s "$GATEWAY_URL/v1/providers" | jq -r '.. | .["[slug]"]? | .id // empty' | head -n 1
```

**2. Update Command (Rotate Secret):**
```bash
PROVIDER_ID="<provider-uuid>"
GATEWAY_URL="http://localhost:8090"

curl -s -X PATCH "$GATEWAY_URL/v1/providers/$PROVIDER_ID" \
  -H "Content-Type: application/json" \
  -d '{
    "client_secret": "NEW_SECRET_VALUE",
    "scopes": ["tweet.read", "users.read", "offline.access"]
  }' | jq .
```

---

## 5. Integration Metadata (Frontend Config)

To help your frontend render dynamic integration lists (icons, names, fields), use the Metadata endpoint.

**Command:**
```bash
curl -s "$GATEWAY_URL/v1/providers/metadata" | jq .
```

**Response:**
Returns a map grouped by type:
```json
{
  "oauth2": { "google": { "scopes": ["openid"] } },
  "api_key": { "freedcamp": { "api_base_url": "..." } }
}
```
