# Getting Started with `pb`

This guide walks through installing `pb`, initializing a Protocol Buffers Editions module, adding external Git dependencies, formatting and linting `.proto` schemas with [`pb-rules`](https://github.com/greatliontech/pb-rules) (including deterministic `--fix`), checking for breaking changes, and generating Go + Connect RPC code inside `pb`'s OS sandbox.

---

## 1. Install `pb`

Install the static binary with Homebrew, Scoop, Nix, `mise`, or Go:

```sh
# macOS / Linux (Homebrew — also installs shell completions)
brew install greatliontech/tap/pb

# Windows (Scoop)
scoop bucket add greatliontech https://github.com/greatliontech/scoop-bucket
scoop install greatliontech/pb

# Nix (Flakes — also installs shell completions)
nix profile install github:greatliontech/pb

# mise
mise use -g github:greatliontech/pb

# Or from source with Go
go install github.com/greatliontech/pb/cmd/pb@latest

pb version
```

For verified [GitHub Releases](https://github.com/greatliontech/pb/releases) (`cosign verify-blob`), Debian/Ubuntu `apt` and Fedora/RHEL `dnf` packages, per-repository `go tool -modfile=tools.mod` pinning, the distroless GHCR container image (`ghcr.io/greatliontech/pb`), and GitHub Actions (`greatliontech/pb-action@v0`), see [`README.md#install`](../../README.md#install). Generate shell completions manually with `pb completion {bash|zsh|fish|powershell}` (see [Editors & CI](editors-and-ci.md)).

---

## 2. Initialize a Module (`pb init`)

Inside a Git repository (or passing an explicit `<host>/<owner>/<repo>` module path), initialize `pb.yaml` (note the verb is `pb init`, not `pb mod init`):

```sh
mkdir orders && cd orders
git init -b main
pb init github.com/acme/orders
```

To keep `.proto` sources inside a `proto/` subdirectory while keeping `pb.yaml` at the repository root, set `root: proto`:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
```

Create `proto/acme/orders/v1/order.proto`:

```protobuf title="proto/acme/orders/v1/order.proto"
edition = "2023";

package acme.orders.v1;

import "google/protobuf/timestamp.proto";

message Order {
  string order_id = 1;
  int64 total_cents = 2;
  google.protobuf.Timestamp created_at = 3;
}

message GetOrderRequest {
  string order_id = 1;
}

message GetOrderResponse {
  Order order = 1;
}

service OrderService {
  rpc GetOrder(GetOrderRequest) returns (GetOrderResponse);
}
```

> [!NOTE]
> All 20 standard `google/protobuf/*.proto` Well-Known Types (`timestamp.proto`, `duration.proto`, `any.proto`, `descriptor.proto`, `go_features.proto`, etc.) are embedded directly inside `pb` and resolve automatically with zero `deps` or `trust` rules. Third-party Google APIs (`google/api/*`, `google/rpc/*`, `google/type/*`) are **not** standard Well-Known Types: add them with `pb dep get github.com/googleapis/googleapis@main` (see [How `pb` Works](concepts.md)).

---

## 3. Format and Compile (`pb fmt` & `pb build`)

Format all `.proto` and `pb` YAML files canonically in place, list owned `.proto` files, and compile a deterministic `FileDescriptorSet`:

```sh
pb fmt -w
pb ls-files
pb build -o orders.binpb
```

Verify formatting without modifying files (ideal for pre-commit hooks and CI):

```sh
pb fmt --check -d
```

---

## 4. Add External Dependencies (`pb dep`)

Add an external `.proto` module directly from its Git repository path with `pb dep get` and verify cached archive digests and provenance offline with `pb dep verify`:

```sh
pb dep get github.com/bufbuild/protovalidate/proto/protovalidate@latest
pb dep verify
```

Import and use the dependency in `proto/acme/orders/v1/order.proto` **before** running `pb dep tidy`. Otherwise, `pb dep tidy` prunes unimported dependencies from `pb.yaml` and `pb.lock`:

```diff
--- a/proto/acme/orders/v1/order.proto
+++ b/proto/acme/orders/v1/order.proto
@@ -2,9 +2,10 @@
 
 package acme.orders.v1;
 
+import "buf/validate/validate.proto";
 import "google/protobuf/timestamp.proto";
 
 message Order {
-  string order_id = 1;
+  string order_id = 1 [(buf.validate.field).string.min_len = 1];
   int64 total_cents = 2;
   google.protobuf.Timestamp created_at = 3;
 }
```

Then run `pb dep tidy` to reconcile `pb.yaml` `deps` to the minimal set of imported modules under Minimal Version Selection (MVS) and prune unused pins from `pb.lock`:

```sh
pb dep tidy
```

---

## 5. Lint, Auto-Fix & Check Breaking Changes (`pb lint`, `pb breaking`)

`pb` embeds zero hardcoded rules, so zero rules run until you import a ruleset. For new repositories, import [`github.com/greatliontech/pb-rules`](https://github.com/greatliontech/pb-rules) (83 Editions-first `celEnv: 1` rules, including 12 deterministic `--fix` rules in `pb:STYLE` and keyless-signed Git release tags):

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
rulesets:
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - pb:EDITIONS
    - pb:STRUCTURE
    - pb:STYLE
breaking:
  against: main
  enable:
    - pb:SOURCE
```

Pin the ruleset in `pb.lock`, run `pb lint` (or `pb lint --fix` to apply deterministic casing/naming fixes atomically), commit your initial baseline on `main`, and run `pb breaking` against `breaking.against`:

```sh
pb dep tidy
pb lint
pb lint --fix
git add . && git commit -m "Initial orders schema"
pb breaking
```

To add a project-local auto-fixing rule right beside your schema, drop a `*.rules.yaml` file in `./rules` and add `local: ./rules` under `rulesets` in `pb.yaml`. Add `local:FIELD_LOWER_SNAKE` to `lint.enable` whenever `enable` is set, and add `pb:FIELD_LOWER_SNAKE_CASE` to `lint.exclude` if you replace `pb:STYLE`'s built-in field-casing quick-fix so the two fixes do not overlap on the same field span (see the full walkthrough with `pb test` in [Lint, Breaking & Custom Rules](lint-breaking-and-rules.md)):

```yaml title="rules/local_fix.rules.yaml"
celEnv: 1
rules:
  - id: FIELD_LOWER_SNAKE
    kind: lint
    target: field
    severity: error
    cel: field.name == case(field.name, "snake")
    message:
      cel: "'field ' + field.name + ' must be lower_snake_case'"
    fix:
      replacement_cel: case(field.name, "snake")
```

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
rulesets:
  local: ./rules
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - local:FIELD_LOWER_SNAKE
    - pb:EDITIONS
    - pb:STRUCTURE
    - pb:STYLE
  exclude:
    - pb:FIELD_LOWER_SNAKE_CASE
```

> [!TIP]
> Migrating from Buf and need exact Buf rule IDs (`buf:STANDARD`, `buf:FILE`)? Import [`github.com/greatliontech/buf-rules@v0.3.0`](https://github.com/greatliontech/buf-rules) or let `pb migrate` configure it for you. See [Migrating from Buf](migrating-from-buf.md).

---

## 6. Generate Code Inside `pb`'s Sandbox (`pb generate`)

Configure OCI plugins from [`pb-plugins`](https://github.com/greatliontech/pb-plugins) under `generate.plugins` and derive language options declaratively via `generate.overrides` so `.proto` files stay free of language-specific boilerplate:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**/*.proto"
      option: go_package
      cel: "'github.com/acme/orders/gen/go/' + dir(file)"
```

Pin the OCI plugin manifest-list digests in `pb.lock` and generate code:

```sh
pb dep tidy
pb generate
```

Every OCI plugin runs inside `pb`'s native OS sandbox (user namespaces + seccomp or Landlock + seccomp on Linux, Seatbelt on macOS, AppContainer + Job Object on Windows) with network access denied, ambient environment variables scrubbed, and generated files committed atomically only after all plugins succeed.

---

## Next Steps

- Understand how `pb` separates project manifests, workspaces, lockfiles, and host settings in [How `pb` Works](concepts.md).
- Coming from Buf? Convert your repository in one command with [Migrating from Buf](migrating-from-buf.md).
- Explore Go, TypeScript, Python, Rust, and JVM generation stacks (plus `--job` / `--all-jobs` and `features.(pb.go).*`) in [Code Generation & Plugins](code-generation-and-plugins.md).
- Require offline cryptographic verification (`trust.posture: require-provenance`) in [Provenance & Trust](provenance-and-trust.md).
- Set up your IDE (`pb lsp`) and CI checks (`pb-action@v0`) in [Editors & CI](editors-and-ci.md).
- Hit an error? See [Troubleshooting](troubleshooting.md).
