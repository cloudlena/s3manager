# AGENTS.md

## Commands

```bash
make build
make run
make test
make lint
make test-emulator # needs the aws-emulator binary; see Testing
go test -run TestHandleBucketsView ./internal/app/s3manager/  # single test
podman compose up  # two RustFS instances at localhost:9000 and :9002; app at localhost:8080
```

## Architecture

There is no database; S3 is the sole source of truth.

**Backend** (`main.go` + `internal/app/s3manager/`): Gorilla mux routes requests to handler factory functions. Each handler receives its dependencies (S3 client, templates, `Options`) via closure, not global state. `S3Instances` is the ordered, immutable list of configured instances, selected by a `{instance}` URL prefix that `WithInstance` resolves before handing the matching client to a single-instance handler; the few handlers that need more than the client (the two views, `HandleCheckPublicAccess` and `HandleGenerateURL`, which signs with the instance's `Presigner`) take `S3Instances` and call `resolveInstance` themselves. The `S3` interface (`s3.go`) wraps the minio-go operations the handlers use. The feature flags the handlers care about are bundled into `s3manager.Options`, which `main.go` fills in; it includes the server side encryption, built once at start-up (`NewServerSideEncryption`) and also sent with reads so that SSE-C objects can be read back.

**Frontend** (`web/`): Server-rendered HTML using three Go templates (`layout.html.tmpl`, `buckets.html.tmpl`, `bucket.html.tmpl`) styled with [BeerCSS](https://www.beercss.com/) (Material Design 3). No JS framework — plain `fetch` plus BeerCSS's `ui()` helper for dialogs, menus and snackbars. `layout.html.tmpl` owns the page shell, the shared `appbar-actions` template (instance switcher, light/dark toggle) and the shared `toast`/`request` helpers; each page template renders its own `<header>` and `<main>`.

Static assets and templates are embedded into the binary via `//go:embed`, and BeerCSS is vendored rather than loaded from a CDN so the app works offline. The icon font is a subset — see `web/static/css/ICONS.md` before adding a new `<i>` icon.

**Auth** (`internal/app/s3manager/auth/`): Optional login in front of the whole app, independent of the S3 credentials. `Authenticator` is the extension point — `NewAnonymous` backs `AUTH_PROVIDER=none`, `NewOIDC` implements the authorization code flow with PKCE via `coreos/go-oidc` and `x/oauth2`. Separate encrypted `gorilla/sessions` cookies hold login state and identity. `auth.Middleware` puts an `Identity` (with a `Role`) into the request context. `auth.RequireRole` requires viewer access on app routes and writer access on mutations.

Roles only ever subtract: `Options` is a global cap, so `effectiveOptions` (`permissions.go`) ANDs each capability with the role and never assigns from it, and a route the configuration disables is not registered at all. `permissions_internal_test.go` pins that invariant.

### Non-obvious behavior

- `HandleBucketView` has two listing paths, picked by `cursorPagingPossible`: the default name-ascending view is listed one page at a time through S3's own `StartAfter`/`MaxKeys` paging (`listObjectPage`), which is why it has no total count; every other view (other sorts, search, `All`, versions) needs the whole prefix and falls back to a scan capped at `maxScanObjects` (`listAllObjects`).
- Objects are only deleted through the bulk endpoint. In the bulk endpoints, a key ending in `/` stands for the whole folder.
- Objects served inline get a content type that can't run scripts, and binary ones the browser can't display are downloaded instead (`inlineContentType`). The one exception is an SVG fetched as an `<img>` (`thumbnail=true` plus `Sec-Fetch-Dest: image`), which is served as an image under a locked-down CSP; the gallery shows thumbnails only for images up to 5 MB.
- `versionId` is honored only when `SHOW_VERSIONS` is on.
- The environment variables are documented in the README.

## Testing

Tests live alongside source files: each handler file has a corresponding `_test.go` in package `s3manager_test`, and the few tests of unexported helpers use `*_internal_test.go` in package `s3manager`. Handler tests use the `S3` mock in `mocks/s3.go`, which moq generates — regenerate with `go generate ./...` if the interface changes. Tests use `github.com/matryer/is` for assertions.

`emulator_test.go` (build tag `emulator`) runs the handlers, wired like `main.go`, against a real S3 API served by [AWS Emulator](https://github.com/aws/aws-emulator). `make test-emulator` (`scripts/test-emulator.sh`) starts the emulator on a free port without request authentication, sets `S3MANAGER_EMULATOR_ENDPOINT` and stops it afterwards. `make test` does not build the file, and with the tag but without that variable the test is skipped. The emulator is a Linux binary, installed from its deb/rpm package, and is looked up on `PATH` or in `AWS_EMULATOR_BIN`. CI runs it in the separate `emulator` job.

## Instructions

- Don't add yourself as a commit author
