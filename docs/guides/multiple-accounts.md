---
icon: material/account-multiple-outline
---

# Several Accounts per Provider

People often hold more than one account with one provider: a work and a
personal Google account, two Slack workspaces. A workspace in Nexus can connect
all of them, resolve the one a call needs, and keep a default for calls that
don't say.

## 1. Let the broker tell accounts apart

Each provider declares how the broker learns which account a consent was for,
in `params.identity` (see
[Telling accounts apart](registering-a-provider.md#telling-accounts-apart)).
Without it, every consent replaces the workspace's connection with that
provider, as before.

## 2. Connect another account

Start a consent with `"prompt": "select_account"`, so the provider shows its
account chooser instead of quietly reusing the account already signed in. The
person picks the account; when the consent completes, the broker finds that
account or adds it beside the others, and the redirect back carries its
`account_id`.

To reconnect one account (for wider scopes, or after it lapsed), start the
consent with its `account_id`: the provider is told to suggest it
(`login_hint`). Only that account's connection is replaced. If the person picks
a different account at the provider, the grant goes to the one they picked and
the redirect's `account_id` says so; the account you named is left as it was.

Through the gateway, the same fields go on `POST /v1/request-connection`
(`prompt`, `account_id`), and the SDKs' connection requests carry them
(`prompt`/`accountId` in TypeScript, `prompt`/`account_id` in Python,
`Prompt`/`AccountID` in Go).

The first account for a provider becomes the workspace's default. A new one
never takes the default by itself.

## 3. List the accounts

```bash
curl "$BROKER/accounts?workspace_id=ws-123&provider_name=google" -H "X-API-Key: $KEY"
```

```json
{"accounts": [
  {"id": "6b7f…", "provider_name": "google", "external_id": "1077…", "label": "ada@work.example",
   "is_default": true, "connection": {"id": "c41d…", "status": "active", "scopes": ["…"], "health_status": "healthy"}},
  {"id": "9e20…", "provider_name": "google", "external_id": "2201…", "label": "ada@home.example",
   "is_default": false, "connection": {"id": "f0a8…", "status": "active", "scopes": ["…"], "health_status": "healthy"}}
]}
```

No credential is ever in a listing.

## 4. Resolve the account a call needs

```bash
# the default account
curl "$BROKER/connections/resolve?workspace_id=ws-123&provider_name=google"
# a named one: by account id, external id, or exact label
curl "$BROKER/connections/resolve?workspace_id=ws-123&provider_name=google&account=ada@home.example"
```

A label two accounts share answers `409 account_ambiguous`; name the account by
its id or external id instead. An account with no active connection answers
`404 account_not_found`.

## 5. Change the default, relabel, disconnect

```bash
curl -X PATCH "$BROKER/accounts/9e20…" -d '{"is_default": true}'
curl -X PATCH "$BROKER/accounts/9e20…" -d '{"label": "Personal"}'
curl -X DELETE "$BROKER/accounts/9e20…?reason=no+longer+used"
```

Disconnecting revokes each of the account's connections through the normal
revocation path (credential destroyed, agent sessions closed, the provider told
where it supports it), then the account. If it was the default, the provider
has no default until another account is made one; resolve then returns the most
recently connected account.

The SDKs have the same calls: `getToken(ws, provider, account)` and
`listAccounts` in TypeScript, `get_cached_token(..., account=)` and `list_accounts` in
Python, `GetCachedTokenForAccount` and `ListAccounts` in Go. Each caches every account
on its own.

## Subject binding

Labels are usually email addresses, so the account routes follow
[subject binding](../concepts/security-model.md#whose-credential-for-whom) as
the token routes do: a request naming a subject is served only for that
subject's workspace.
