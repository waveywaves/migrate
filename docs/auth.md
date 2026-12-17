# Configure Google sign-in on a self-hosted stage

`m2sh convex auth configure` configures an **existing** [AWS or Google Cloud stage](run-a-stage.md). It does not provision a stage, deploy code, import users, register a client with Google, or change the source. Your app must already use Convex Auth with a Google provider and its HTTP routes.

Three origins are involved:

| Origin | Example | Used for |
| --- | --- | --- |
| Convex cloud API | `https://cloud.preview.example.com` | Next.js build and WebSocket connections |
| Convex site | `https://site.preview.example.com` | Google callback, issuer and public keys |
| Frontend | `https://preview.example.com` | `SITE_URL`, where the user returns after login |

**Private IAP-only stages are not browser-ready.** Configure distinct HTTPS origins before setting up Google login. Do not register the tester's `127.0.0.1`, switch the production frontend, or expose the admin API.

## 1. Get the callback

Use the same provider flags as `up`, or set `M2SH_GCP_PROJECT` and `M2SH_GCP_REGION` together (AWS: `M2SH_AWS_PROFILE` instead). `up` still requires explicit provider flags. No active cloud project is inferred.

```sh
export M2SH_GCP_PROJECT=my-project
export M2SH_GCP_REGION=us-central1
m2sh convex auth configure --stage rehearsal --provider google --client separate
```

Without `--google-secret` this prints the callback only. Omit `--client` for an interactive choice, or use `--client skip` to leave authentication unchanged.

## 2. Choose the Google web client

- **Separate**: use a rehearsal Google OAuth project and client. Register only the displayed callback, for example `https://site.preview.example.com/api/auth/callback/google`.
- **Existing**: for a migration within the same production environment, add the new callback to the existing web client **without removing the old callback**. Use `--client existing` below. This permits multiple redirects, but still requires an exact match for the new one. Do not share production credentials with a test stage.

Store the refreshed Google **Web application** credentials JSON (`web.client_id`, `web.client_secret`, `web.redirect_uris`) as one secret in the stage's AWS Secrets Manager or Google Secret Manager. Grant the operator read access to that secret and the stage admin secret. Supply only the **secret name** to `m2sh`; never paste values into command arguments, Git, or logs. Google registration is checked against this JSON, not queried live.

## 3. Review and apply

Put the official `convex` CLI on `PATH` (target version `1.41.0`). The plan reads destination settings and named secrets but writes nothing. Run from a trusted machine or a protected runner.

```sh
m2sh convex auth configure --stage rehearsal --provider google \
  --client separate --google-secret rehearsal-google-web \
  --frontend-url https://preview.example.com

# Repeat with --apply only after checking the target and callback.
m2sh convex auth configure --stage rehearsal --provider google \
  --client separate --google-secret rehearsal-google-web \
  --frontend-url https://preview.example.com --apply
```

`--apply` adds missing `SITE_URL`, `AUTH_GOOGLE_ID`, and `AUTH_GOOGLE_SECRET`. When both signing settings are absent it generates a fresh RS256 `JWT_PRIVATE_KEY` and matching `JWKS`. A matching pair is preserved. Different existing values, incomplete or invalid signing keys, a conflicting `CUSTOM_AUTH_SITE_URL`, mock users or OTP bypass stop the operation. Resolve these deliberately; this command never forces a replacement. For apps already using Resend OTP, `--resend-secret NAME` adds a separate raw Resend API key. This does not configure a sender domain or send mail.

## 4. Verify

```sh
m2sh convex status --stage rehearsal --auth \
  --google-secret rehearsal-google-web --frontend-url https://preview.example.com
```

Plain `status` does not retrieve an admin credential. `--auth` checks destination settings and compares the live issuer and public key documents with the stage configuration. Supply `--google-secret` to check the callback and client against the saved Google JSON. Optional `--verify-session` reads `M2SH_SESSION_JWT` from the environment; inject a short-lived **destination Convex Auth token** securely, not a Google ID token. It checks signature, issuer, audience, and time bounds without printing the token.

These checks alone do not prove a live Google login, session revocation status, or successful migration. Sign in through the rehearsal frontend with a controlled account. Confirm the return URL, expected existing user ID, agency membership and permissions; verify that another tenant's data stays inaccessible. Do not switch production traffic based only on a green configuration check.
