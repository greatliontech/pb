# Private Origins, Proxies & OCI Registries

`pb` supports private Git repositories (over both HTTPS and SSH), corporate module proxies, internal PKI / Sigstore instances, and private OCI plugin registries out of the box — while keeping repository `pb.yaml` and `pb.lock` files 100% portable and free of host credentials or transport URLs (see [How `pb` Works](concepts.md)).

All transport and credential settings live in host-scoped `PB*` environment variables or `<UserConfigDir>/pb/config.yaml` (`$XDG_CONFIG_HOME/pb/config.yaml` on Linux, `~/Library/Application Support/pb/config.yaml` on macOS, `%AppData%\pb\config.yaml` on Windows).

---

## 1. Private Git Repositories over HTTPS

When `pb` connects directly to an `https://` Git origin (and to `https://` module proxies via `.netrc`), it resolves credentials in strict priority order:

1. **Host-exact `.netrc` (`PBNETRC` or `~/.netrc`, `~/_netrc` on Windows)**:
   - Matches exact `machine <host>` entries only (`default` stanzas are ignored so credentials never leak to unrelated hosts).
   - Setting `PBNETRC=/path/to/netrc` (or `netrc:` in `pb/config.yaml`) fails closed if the file cannot be read.
2. **Git `credential.helper` (direct Git HTTPS connections)**:
   - Reads protected user and system Git configuration (`~/.gitconfig`, `$XDG_CONFIG_HOME/git/config`, `/etc/gitconfig`) — **never** repository-local `.git/config` — and invokes configured helpers (`gh auth git-credential`, Git Credential Manager, `osxkeychain`, `libsecret`, `cache`, etc.) in **read-only `get` mode** strictly over `https://`.
   - If a global helper declines or exits non-zero for an unknown host, `pb` cleanly continues to the next configured source.
3. **`~/.git-credentials` / `$XDG_CONFIG_HOME/git/credentials`**:
   - Read-only lookup strictly over `https://` (`pb` never invokes `store`/`erase` and never mutates credential files on disk).

### GitHub CLI / GCM Zero-Config Setup

If `gh auth setup-git` or Git Credential Manager is already configured for `git clone https://...`, `pb dep tidy` and `pb breaking --against https://...` authenticate automatically with zero extra configuration.

### CI Token via `.netrc`

```sh
umask 077
cat > "$RUNNER_TEMP/pb.netrc" <<EOF
machine github.com login x-access-token password ${GH_PAT}
machine gitlab.corp.internal login oauth2 password ${GITLAB_TOKEN}
EOF
export PBNETRC="$RUNNER_TEMP/pb.netrc"
export PBNOPROXY="github.com/acme/*,gitlab.corp.internal/*"
pb dep tidy --locked
```

In GitHub Actions, [`greatliontech/pb-action`](https://github.com/greatliontech/pb-action) provisions an isolated `0600` `.netrc` for the GitHub host automatically via its `token:` input (and honors `PBNETRC` when you supply a custom multi-host `.netrc`) — see [Editors & CI](editors-and-ci.md).

---

## 2. Private Git Repositories over SSH (`PBSSH` / `ssh:`)

Route private module prefixes over SSH (`git-upload-pack`) by setting `PBSSH` or `ssh:` in `pb/config.yaml`:

```text
<glob>[=[<user>@]<host>[:<port>]]
```

### Key Behaviors

- **Skips `?pb-get=1` HTTPS discovery**: When `PBSSH` matches `<module-path>`, `pb` skips unauthenticated `GET https://<module-path>?pb-get=1` meta-tag probing and fetches the Git repository directly over SSH.
- **Canonical `pb.lock` identity**: Even when fetched over a custom SSH host/port override, `pb.lock` records the canonical `https://<origin-host>/<repo>` URL so lockfiles remain identical across teammates using SSH on laptops and HTTPS in CI.
- **Specificity**: When multiple comma-separated rules match a module path, the rule with more `/` segments wins (then longer literal prefix, then last-rule-wins).
- **`pb breaking --against` rewrites**: `PBSSH` endpoint overrides apply equally to `pb breaking --against https://github.com/acme/orders.git#main` and `ssh://alice@github.com/acme/orders.git#main` (preserving `alice` when the rule omits `<user>@`).

### Common SSH Routing Recipes

```yaml title="pb/config.yaml"
# Route GitHub org over SSH on port 443 (corporate firewall friendly)
# and internal Git host over a custom SSH user and port:
noproxy: github.com/acme/*,git.corp.internal/*
ssh: github.com/acme/*=ssh.github.com:443,git.corp.internal/*=deploy@git.corp.internal:2222
```

Equivalent environment variables:

```sh
export PBNOPROXY="github.com/acme/*,git.corp.internal/*"
export PBSSH="github.com/acme/*=ssh.github.com:443,git.corp.internal/*=deploy@git.corp.internal:2222"
```

### SSH Keys, Agents, and `known_hosts`

- **Merged Agent + Keyfile Auth**: `pb` combines public keys from the host SSH agent and readable unencrypted `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}` keyfiles (agent keys first, deduplicated by public key) into a **single** SSH `publickey` authentication method — so if an agent offers a personal key that a corporate server declines, the same SSH handshake seamlessly continues to `~/.ssh/id_ed25519` without burning authentication attempts.
- **Linux & macOS**: Connects to the Unix socket in `SSH_AUTH_SOCK`, falling back to `~/.ssh/id_*` when `SSH_AUTH_SOCK` is unset.
- **Windows**: Connects to `\\.\pipe\...` named pipes in `SSH_AUTH_SOCK` (with automatic backoff on transient `ERROR_PIPE_BUSY`), and **opportunistically tries `\\.\pipe\openssh-ssh-agent`** when `SSH_AUTH_SOCK` is unset on Windows.
- **Strict Host-Key Verification**: Verified against `SSH_KNOWN_HOSTS` (if set) or `~/.ssh/known_hosts` + `/etc/ssh/ssh_known_hosts` (`%ProgramData%\ssh\ssh_known_hosts` on Windows). Unknown or mismatched host keys always fail closed (`pb` never disables host-key checking).

> [!TIP]
> When routing through `ssh.github.com:443` or a custom port `:2222`, ensure `[ssh.github.com]:443` or `[git.corp.internal]:2222` is present in `~/.ssh/known_hosts` (or `SSH_KNOWN_HOSTS` in CI).

---

## 3. Private Stateless Module Proxies & Air-Gapped CI

Configure an internal module proxy mirror with fallback to direct Git origins on `404` / `410`, while bypassing the proxy for internal modules:

```yaml title="pb/config.yaml"
proxy: https://pb-proxy.corp.internal,direct
noproxy: github.com/acme-internal/*,git.corp.internal/*
```

For completely air-gapped CI stages (after pre-warming `PBCACHE` via `pb dep download --locked`), forbid all module and plugin network traffic:

```sh
PBPROXY=off PBPLUGINPULL=never pb check --locked
PBPROXY=off PBPLUGINPULL=never pb generate --locked
```

---

## 4. Private OCI Plugin Registries

`pb generate`, `pb dep {tidy, update, download}`, `pb plugin {build, push}`, and `pb migrate` authenticate to private OCI registries (`ghcr.io`, AWS ECR, GCP Artifact Registry, Azure ACR, Harbor, Artifactory, or internal `registry.corp.internal:5000`) via an environment-aware keychain:

1. `DOCKER_AUTH_CONFIG` (inline Docker `config.json` JSON string — ideal for CI secrets)
2. `$DOCKER_CONFIG/config.json` (default `~/.docker/config.json`), including `credsStore` and registry-scoped `credHelpers` (`docker-credential-ecr-login`, `docker-credential-gcloud`, `docker-credential-acr-env`, `docker-credential-osxkeychain`, etc.)
3. `REGISTRY_AUTH_FILE`, `$XDG_RUNTIME_DIR/containers/auth.json`, and `$XDG_CONFIG_HOME/containers/auth.json` (Podman / `skopeo` / `buildah` login stores)

### Publishing and Consuming a Private OCI Plugin

Build and push a multi-platform plugin image without a Docker daemon:

```sh
pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 \
  --entrypoint /protoc-gen-acme \
  --executable protoc-gen-acme \
  --platform linux/amd64=./dist/linux_amd64 \
  --platform linux/arm64=./dist/linux_arm64 \
  --platform darwin/arm64=./dist/darwin_arm64 \
  --platform windows/amd64=./dist/windows_amd64
```

Reference it in `pb.yaml` and enforce provenance (or `allow-unsigned` for an internal unsigned registry):

```yaml title="pb.yaml"
module: github.com/acme/orders
generate:
  plugins:
    - ref: ghcr.io/acme/protoc-gen-acme:v1.0.0
      out: gen/acme
trust:
  posture: allow-unsigned
  plugins:
    - prefix: ghcr.io/acme/protoc-gen-acme
      posture: require-provenance
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/protoc-gen-acme/.github/workflows/release.yml@refs/tags/**
```
