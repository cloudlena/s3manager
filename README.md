# S3 Manager

[![Build Status](https://github.com/cloudlena/s3manager/actions/workflows/main.yml/badge.svg)](https://github.com/cloudlena/s3manager/actions)

A Web GUI written in Go to manage S3 buckets from any provider.

![Screenshot](https://raw.githubusercontent.com/cloudlena/s3manager/main/screenshot.png)

## Features

- Manage several S3 accounts side by side and switch between them
- List, create and delete buckets
- View and edit a bucket's policy, including making a bucket publicly readable
- List a bucket's objects with search, sorting and pagination
- Upload single objects or whole folders to a bucket
- Download an object, or several selected ones as a ZIP archive
- Open an object in the browser
- Delete a single object or several selected ones
- Create a time-limited download link for an object
- Check whether an object is publicly accessible and copy its public link
- Show object metadata (including user metadata) and object versions
- Optionally require a login through an OpenID Connect provider, with viewer and writer roles

## Usage

### Configuration

The application is configured with environment variables.

#### S3 instances

Every S3 account the app should manage is configured with a numbered set of
variables, starting at `S3_1_`. The app stops looking at the first number that
has no `NAME`, so the numbering must not have gaps. Each instance appears in
the app under its `NAME` and is reachable under `/<NAME>/buckets` (or
`/<NUMBER>/buckets`), so pick names that work in a URL:

```shell
S3_1_NAME=production
S3_1_ENDPOINT=s3.amazonaws.com
S3_1_ACCESS_KEY_ID=XXX
S3_1_SECRET_ACCESS_KEY=xxx

S3_2_NAME=backups
S3_2_ENDPOINT=minio.example.com:9000
S3_2_ACCESS_KEY_ID=YYY
S3_2_SECRET_ACCESS_KEY=yyy
```

A single instance may also be configured without a number (it is then named
`Default`), which is how earlier versions of the app were configured:

```shell
ENDPOINT=s3.amazonaws.com
ACCESS_KEY_ID=XXX
SECRET_ACCESS_KEY=xxx
```

At least one instance must be configured. Each instance reads these variables:

- `NAME`: The name the instance is shown and addressed under (required in the numbered form)
- `ENDPOINT`: The endpoint of your S3 server (defaults to `s3.amazonaws.com`)
- `REGION`: The region of your S3 server (defaults to unset)
- `ACCESS_KEY_ID`, `SECRET_ACCESS_KEY`: Your S3 key pair (required unless `USE_IAM` is `true` or `SIGNATURE_TYPE` is `Anonymous`)
- `USE_IAM`: Use IAM role instead of key pair (defaults to `false`)
- `IAM_ENDPOINT`: Endpoint for IAM role retrieving (defaults to unset, which works for AWS)
- `USE_SSL`: Whether your S3 server uses SSL or not (defaults to `true`)
- `SKIP_SSL_VERIFICATION`: Whether the HTTP client should skip SSL verification (defaults to `false`)
- `SIGNATURE_TYPE`: The signature type to be used (defaults to `V4`; valid values are `V2, V4, V4Streaming, Anonymous`). `Anonymous` sends unsigned requests, which is how public buckets are browsed
- `BUCKET_LOOKUP`: How buckets are addressed in requests (defaults to `Auto`; valid values are `Auto, DNS, Path`). `DNS` uses `bucket.endpoint`, `Path` uses `endpoint/bucket` and `Auto` picks per provider. Set it to `DNS` if your provider answers with `Virtual host domain is required while accessing a specific bucket`
- `PUBLIC_URL`: A template for the public links of objects, for when they are served from a CDN or a custom domain (defaults to unset, which links to the object on `ENDPOINT` following `BUCKET_LOOKUP`). `{key}` is replaced by the object key and `{bucket}` by the bucket name, for example `https://files.example.com/{bucket}/{key}`; `{key}` is required
- `PRESIGN_URL`: The address time-limited download links are signed for, for when the app reaches S3 under an address the link's users can't, such as a container network name (defaults to unset, which signs them for `ENDPOINT`). It is a URL without a path, for example `https://s3.example.com`, and requires `REGION`. The links must reach S3 with this host name unchanged, since it is part of the signature
- `BUCKETS`: A comma-separated list of bucket names to show in addition to the ones the instance lists itself (defaults to unset), for example public buckets owned by someone else. They are shown even if the instance refuses to list its buckets, as it does for anonymous access

#### Application

These variables apply to the whole app and are never prefixed:

- `PORT`: The port the app should listen on (defaults to `8080`)
- `ALLOW_DELETE`: Enable deleting objects, folders and empty buckets (defaults to `true`)
- `LIST_RECURSIVE`: List all objects in buckets recursively (defaults to `false`)
- `SHOW_VERSIONS`: Show all object versions in bucket view and enable version-specific downloads (defaults to `false`; bucket must have versioning enabled)
- `SHOW_METADATA`: Show the object metadata action and enable the metadata endpoint (defaults to `true`)
- `TZ`: IANA timezone used when displaying object Last Modified times (defaults to UTC; for example `Europe/Berlin`)
- `BUCKET_NAME`: Show only this bucket, or these comma-separated buckets, in the bucket list of every instance (defaults to unset, showing all buckets). It only filters the list: other buckets can still be opened by name or URL, so it is not an access restriction
- `SSE_TYPE`: The server side encryption applied to uploaded objects (defaults to unset, which leaves it off; valid values are `SSE`, `KMS` and `SSE-C`)
- `SSE_KEY`: The key for `KMS` (a key ID) or `SSE-C` (exactly 32 bytes). With `SSE-C` the key is also sent when reading objects, since they can't be read without it; download links and public links don't carry it and so don't work for such objects
- `TIMEOUT`: The read and write timeout in seconds (defaults to `600`)
- `ROOT_URL`: A root URL prefix if running behind a reverse proxy (defaults to unset)

#### Authentication

Authentication is optional. With no new settings S3 Manager stays open and the
existing feature flags apply. Set `AUTH_PROVIDER=oidc` to require login for
every instance, page and S3 API route. Static assets and the login and callback
routes remain public. Invalid settings or failed discovery stop startup.

**OIDC roles restrict S3 Manager functionality. They do not create individual
S3 IAM identities or bucket-level permissions.** All users of an instance share
its configured S3 credentials. Limit those credentials with S3 policies. Use
separate deployments for teams that need different access to storage.

| Variable | Meaning |
| --- | --- |
| `AUTH_PROVIDER` | `none` (default) or `oidc`. |
| `AUTH_ANONYMOUS_ROLE` | With `none`, everyone gets `writer` (default) or `viewer`. A role of `none` prevents startup. |
| `OIDC_ISSUER` | Required HTTPS issuer URL, including any tenant path. The standard URL ending in `/.well-known/openid-configuration` also works when removing that suffix gives the exact issuer. |
| `OIDC_CLIENT_ID` | Required registered client ID. |
| `OIDC_CLIENT_SECRET` | Omit for a public client. Supply the registered secret for a confidential client. |
| `OIDC_REDIRECT_URL` | Required absolute public URL ending in `/auth/callback`. Include `ROOT_URL` before that path. Register this exact URL without a query or fragment. |
| `OIDC_SCOPES` | Comma- or space-separated scopes, default `profile,email`. The app always requests `openid`. |
| `OIDC_CA_CERT_FILE` | Optional path to a readable PEM CA bundle in the container or on the host running S3 Manager. |
| `OIDC_CA_CERT` | Optional PEM bundle supplied directly, including line breaks. Choose either this or `OIDC_CA_CERT_FILE`. |
| `OIDC_ROLE_CLAIM` | Top-level claim from the verified ID token, default `groups`. |
| `OIDC_VIEWER_GROUPS` | Comma-separated values granting viewer access. |
| `OIDC_WRITER_GROUPS` | Comma-separated values granting writer access. Configure at least one of the two group lists. |
| `OIDC_DEFAULT_ROLE` | Unmatched users get `none` (default, HTTP 403), `viewer` or `writer`. A non-denying default grants access even when the claim is missing. |
| `SESSION_SECRET` | Required for OIDC. Generate a private random secret of at least 32 bytes, for example with `openssl rand -hex 32`. Use a separate secret per deployment and share it across replicas. |
| `SESSION_MAX_AGE` | Positive integer seconds, default `28800` (8 hours). The server enforces this limit even if the client keeps sending the cookie. |
| `SESSION_COOKIE_SECURE` | Defaults to `true`. Only use `false` for local HTTP callbacks on `localhost`, `127.0.0.1` or `[::1]`. |

##### Roles

Configure the provider to include an administrator-controlled claim in the
**ID token**. Use an array of strings for group names containing spaces.
S3 Manager splits a string claim on whitespace and compares values exactly,
including case. A match in both lists gives writer access.

- **Viewers** can browse, download, create presigned download links and read bucket policies.
- **Writers** can also create buckets, upload objects, change policies and delete data where enabled.

Roles apply across all configured instances. A writer cannot turn on a disabled
feature such as deletion with `ALLOW_DELETE=false`. A presigned link can still
be used outside the app after logout until the link expires. Restrict policy
changes and object overwrites at S3 if writers must not have those capabilities.

##### Container example with a public client

Register a public Authorization Code client, require PKCE with S256 and enable
the scopes that supply your role claim. Configure the provider to issue the ID
token for this client alone. Both client types use PKCE. The public
client sends its ID without a secret. For a confidential client also pass
`-e OIDC_CLIENT_SECRET` from a protected environment. The app supports HTTP
Basic and providers advertising `client_secret_post`.

The example uses Podman. The same commands work with Docker by replacing
`podman` with `docker`. Export `ACCESS_KEY_ID` and `SECRET_ACCESS_KEY` for S3,
place the provider CA in `id-ca.pem` and point an HTTPS reverse proxy for
`files.example.org` at the local port.

```sh
podman build -f Containerfile -t s3manager:oidc .
# Generate once and retain securely for subsequent starts.
export SESSION_SECRET="$(openssl rand -hex 32)"
podman run --rm -p 127.0.0.1:8080:8080 \
  -e ENDPOINT=s3.example.org -e ACCESS_KEY_ID -e SECRET_ACCESS_KEY \
  -e AUTH_PROVIDER=oidc -e SESSION_SECRET \
  -e OIDC_ISSUER=https://id.example.org -e OIDC_CLIENT_ID=s3manager \
  -e OIDC_REDIRECT_URL=https://files.example.org/auth/callback \
  -e OIDC_SCOPES=profile,email,groups -e OIDC_ROLE_CLAIM=groups \
  -e OIDC_VIEWER_GROUPS=readers -e OIDC_WRITER_GROUPS=writers \
  -v "$PWD/id-ca.pem:/etc/oidc/ca.pem:ro" -e OIDC_CA_CERT_FILE=/etc/oidc/ca.pem \
  s3manager:oidc
```

The example mounts the PEM file read-only. Set `OIDC_CA_CERT_FILE` to its path
inside the container. To supply inline PEM instead, replace the mount and
file setting with `-e OIDC_CA_CERT="$(cat id-ca.pem)"`. Omit both settings
when the provider already uses a trusted CA. Restart S3 Manager after changing
the bundle.

The optional bundle extends the system roots for discovery, token exchange and
signing key retrieval. TLS verification stays enabled. S3 settings such as
`SKIP_SSL_VERIFICATION` have no effect on OIDC. Browsers must also trust the
provider and application certificates.

##### Login and session security

- The app signs and encrypts the session cookie. Replicas with the same configuration can validate it across restarts. A copied cookie remains usable after browser logout until expiry. Rotate `SESSION_SECRET` on all replicas to invalidate all sessions.
- Serve the app on a dedicated HTTPS origin. Preserve the public Host and browser origin headers through proxies. If using a path prefix, strip it before forwarding and set `ROOT_URL` to the external prefix. Exclude callback query strings from proxy logs.
- Login state expires after 10 minutes. S3 Manager checks state, nonce, signature, issuer, audience and expiration. The provider verifies the PKCE challenge. Cookies use `HttpOnly` and `SameSite=Lax`.
- API requests without a session receive HTTP 401. Insufficient permissions return 403. For non-GET requests send the public `Origin` header or use a same-origin browser request. Logout requires POST to `/auth/logout`.
- Logout clears the browser cookie and redirects to the provider's end-session endpoint if advertised. The provider may keep its own SSO session. Group changes take effect at the next login. Choose a short session lifetime if fast removal matters.

### Browsing large buckets

The default bucket view (sorted by name ascending, unsearched) asks S3 for one
page of objects at a time, so it is fast for any bucket size. Since S3 never
reports how much it did not return, that view has no total object count and no
last page to jump to. Any other view (another sort, a search, `All` items per page or `SHOW_VERSIONS`)
loads the whole location instead and stops after 10,000 objects, saying so on the
page. Search or open a folder to reach the rest.

### Browsing public buckets

Public buckets, such as the datasets of the
[Registry of Open Data on AWS](https://registry.opendata.aws/), can be browsed
without an account by configuring an instance for anonymous access and naming the
buckets to show:

```shell
SIGNATURE_TYPE=Anonymous
REGION=us-east-1
BUCKETS=noaa-ghcn-pds
```

Anonymous requests cannot look up the region of a bucket, so `REGION` has to
match it; a bucket in another region reports the region it is in. Any other
bucket can be opened by name with the folder button of the bucket list, even if
it isn't configured. Public buckets usually only allow reading, so uploading and
deleting fails on them.

### Deployment

The container image is available on [Docker Hub](https://hub.docker.com/r/cloudlena/s3manager/):

```shell
podman run -p 8080:8080 -e 'ENDPOINT=s3.amazonaws.com' -e 'ACCESS_KEY_ID=XXX' -e 'SECRET_ACCESS_KEY=xxx' docker.io/cloudlena/s3manager
```

For Kubernetes, there is a [Helm chart](https://github.com/sergeyshevch/s3manager-helm).

Releases and the `latest` image come with [SLSA Build Level 3](https://slsa.dev/) provenance, which can be checked with [slsa-verifier](https://github.com/slsa-framework/slsa-verifier):

```shell
slsa-verifier verify-artifact s3manager_1.2.3_linux_amd64.tar.gz --provenance-path multiple.intoto.jsonl --source-uri github.com/cloudlena/s3manager --source-tag v1.2.3
slsa-verifier verify-image docker.io/cloudlena/s3manager@sha256:... --source-uri github.com/cloudlena/s3manager --source-tag v1.2.3
slsa-verifier verify-image docker.io/cloudlena/s3manager@sha256:... --source-uri github.com/cloudlena/s3manager --source-branch main
```

### Running behind a reverse proxy

Everyone with access to S3 Manager can use all of its [S3 instances](#s3-instances), so to give each team only its own accounts, run one S3 Manager per team behind a reverse proxy that authenticates each location, and set each one's `ROOT_URL` to the location it is served under.

If the nginx configuration block looks like:

```nginx
location /teamx/ {
    proxy_pass http://s3manager-teamx:8080/;
    auth_basic "teamx";
    auth_basic_user_file /conf/teamx-htpasswd;
}
location /teamy/ {
    proxy_pass http://s3manager-teamy:8080/;
    <other nginx settings>
}
```

Then the instance behind the `s3manager-teamx` service has `ROOT_URL=teamx` and the instance behind `s3manager-teamy` has `ROOT_URL=teamy`.

## Development

```shell
podman compose up  # two RustFS instances and an S3 Manager for both at http://localhost:8080
make run
make test
make lint
make build-image
```

## Star History

<a href="https://star-history.dera.page/cloudlena/s3manager?style=github">
 <picture>
   <source media="(prefers-color-scheme: dark)" srcset="https://star-history.dera.page/svg?repos=cloudlena/s3manager&theme=dark&style=github" />
   <source media="(prefers-color-scheme: light)" srcset="https://star-history.dera.page/svg?repos=cloudlena/s3manager&style=github" />
   <img alt="Star History Chart" src="https://star-history.dera.page/svg?repos=cloudlena/s3manager&style=github" />
 </picture>
</a>
