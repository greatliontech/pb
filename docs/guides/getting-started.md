# Getting Started with `pb`

This guide walks through installing `pb`, initializing a Protocol Buffers module, adding external Git dependencies, formatting and linting `.proto` schemas, checking for breaking changes, and generating Go + Connect RPC code inside `pb`'s OS sandbox.

---

## 1. Install `pb`

Download a pre-built static binary (`pb-linux-amd64`, `pb-linux-arm64`, `pb-darwin-amd64`, `pb-darwin-arm64`, `pb-windows-amd64.exe`, or `pb-windows-arm64.exe`) and verify `checksums.txt` from [GitHub Releases](https://github.com/greatliontech/pb/releases), or build from source with Go:

```sh
go install github.com/greatliontech/pb/cmd/pb@latest
pb version
```

From a local `pb` checkout, `task install` builds `./cmd/pb` into `~/.local/bin/pb` and installs `zsh` completions. Generate completions for other shells with `pb completion {bash|zsh|fish|powershell}` (see [Editors & CI](editors-and-ci.md)).

---

## 2. Initialize a Module (`pb init`)

Inside a Git repository (or passing an explicit `<host>/<owner>/<repo>` module path), initialize `pb.yaml`:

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
> All 20 standard `google/protobuf/*.proto` Well-Known Types (`timestamp.proto`, `duration.proto`, `any.proto`, `descriptor.proto`, etc.) are embedded directly inside `pb` and resolve automatically with zero `deps` in `pb.yaml`.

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

Once your `.proto` files import declarations from that dependency (for example `import "buf/validate/validate.proto";`), run `pb dep tidy` to reconcile `pb.yaml` `deps` to the minimal set of imported modules under Minimal Version Selection (MVS) and prune unused pins from `pb.lock`:

```sh
pb dep tidy
```

---

## 5. Lint and Check Breaking Changes (`pb lint`, `pb breaking`, `pb check`)

`pb` embeds zero hardcoded rules; instead, you import version-pinned `celEnv: 1` rulesets such as [`github.com/greatliontech/buf-rules`](https://github.com/greatliontech/buf-rules) or author local `*.rules.yaml` files:

```yaml title="pb.yaml"
module: github.com/acme/orders
root: proto
lint:
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.2.2
      alias: buf
  enable:
    - buf:STANDARD
breaking:
  against: main
  rulesets:
    - path: github.com/greatliontech/buf-rules
      version: v0.2.2
      alias: buf
  enable:
    - buf:FILE
```

Pin the ruleset in `pb.lock`, run `pb lint`, commit your initial baseline on `main`, and run `pb check` (which runs both `lint` and `breaking` against `breaking.against`):

```sh
pb dep tidy
pb lint
git add . && git commit -m "Initial orders schema"
pb check
```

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
      cel: "\"github.com/acme/orders/gen/go/\" + dir(file)"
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
- Explore Go, TypeScript, Python, Rust, and JVM generation stacks in [Code Generation & Plugins](code-generation-and-plugins.md).
- Set up your IDE (`pb lsp`) and CI checks (`pb-action`) in [Editors & CI](editors-and-ci.md).
