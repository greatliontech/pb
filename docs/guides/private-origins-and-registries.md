# Private Origins, Proxies & OCI Registries

`pb` supports private Git repositories (over both HTTPS and SSH), corporate module proxies, internal PKI / Sigstore instances, and private OCI plugin registries out of the box, while keeping repository `pb.yaml` and `pb.lock` files 100% portable and free of host credentials or transport URLs (see [How `pb` Works](concepts.md)).

All transport and credential settings live in host-scoped `PB*` environment variables or `<UserConfigDir>/pb/config.yaml` (`$XDG_CONFIG_HOME/pb/config.yaml` on Linux, `~/Library/Application Support/pb/config.yaml` on macOS, `%AppData%\pb\config.yaml` on Windows). Coming from Go? Use `PBNOPROXY` and `PBPROXY` (see [Where are `PBDIRECT` and `PBNOSUM`?](troubleshooting.md#where-are-pbdirect-and-pbnosum)).

> [!NOTE]
> **Host binaries & public-repo credential hygiene:** `pb` never invokes host `git`, `ssh`, `protoc`, or `cosign` binaries (outside sandboxed plugin execution, such as opt-in `local:` / `--plugin-override` plugins, macOS `sandbox-exec`, or `docker`/`podman` on container fallback, it only spawns user-configured Git `credential.helper` / Docker `credsStore` and `credHelpers` helpers). Direct Git HTTPS fetches consult `.netrc`/helpers only after HTTP `401`, and SSH keys/agents are untouched unless `PBSSH` or an explicit `ssh://` or SCP (`user@host:repo.git`) URL is used. However, `?pb-get=1` HTTPS discovery / `PBPROXY` sends host-exact `.netrc` Basic Auth proactively, and `ocifs` consults matching host entries in `~/.docker/config.json`, so clear expired `github.com` or `ghcr.io` tokens there if public fetches return `401`.

---

## 1. Private Git Repositories over HTTPS

When `pb` connects directly to an `https://` Git origin (and to `https://` module proxies via `.netrc`), it resolves credentials in strict priority order:

1. **Host-exact `.netrc` (`PBNETRC` or `~/.netrc`, `~/_netrc` on Windows)**:
   - Matches exact `machine <host>` entries only (`default` stanzas are ignored so credentials never leak to unrelated hosts).
   - Setting `PBNETRC=/path/to/netrc` (or `netrc:` in `pb/config.yaml`) fails closed if the file cannot be read.
2. **Git `credential.helper` (direct Git HTTPS connections)**:
   - Reads protected user and system Git configuration (`~/.gitconfig`, `$XDG_CONFIG_HOME/git/config`, `/etc/gitconfig`), **never** repository-local `.git/config`, and invokes configured helpers (`gh auth git-credential`, Git Credential Manager, `osxkeychain`, `libsecret`, `cache`, etc.) in **read-only `get` mode** strictly over `https://`.
   - If a global helper declines or exits non-zero for an unknown host, `pb` cleanly continues to the next configured source.
3. **`~/.git-credentials` / `$XDG_CONFIG_HOME/git/credentials`**:
   - Read-only lookup strictly over `https://` (`pb` never invokes `store`/`erase` and never mutates credential files on disk).

### GitHub CLI / GCM Zero-Config Setup

If `gh auth setup-git` or Git Credential Manager is configured for `git clone https://...`, `pb dep tidy` and `pb breaking --against https://...` authenticate automatically:

```sh
gh auth login
gh auth setup-git
pb dep tidy
```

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

In GitHub Actions, [`greatliontech/pb-action@v0`](https://github.com/greatliontech/pb-action) provisions an isolated `0600` `.netrc` for the GitHub host automatically via its `token:` input (and honors `PBNETRC` when you supply a custom multi-host `.netrc`). See [Editors & CI](editors-and-ci.md).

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

- **Merged Agent + Keyfile Auth**: `pb` combines public keys from the host SSH agent and readable unencrypted `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}` keyfiles (agent keys first, deduplicated by public key) into a **single** SSH `publickey` authentication method, so if an agent offers a personal key that a corporate server declines, the same SSH handshake seamlessly continues to `~/.ssh/id_ed25519` without burning authentication attempts.
- **Linux & macOS**: Connects to the Unix socket in `SSH_AUTH_SOCK`, falling back to `~/.ssh/id_*` when `SSH_AUTH_SOCK` is unset.
- **Windows**: Connects to `\\.\pipe\...` named pipes in `SSH_AUTH_SOCK` (with automatic backoff on transient `ERROR_PIPE_BUSY`), and **opportunistically tries `\\.\pipe\openssh-ssh-agent`** when `SSH_AUTH_SOCK` is unset on Windows.
- **Strict Host-Key Verification**: Verified against `SSH_KNOWN_HOSTS` (if set) or `~/.ssh/known_hosts` + `/etc/ssh/ssh_known_hosts` (`%ProgramData%\ssh\ssh_known_hosts` on Windows). Unknown or mismatched host keys always fail closed (`pb` never disables host-key checking). For non-port-22 endpoints, add bracketed `[host]:port` entries or pin an explicit CI `SSH_KNOWN_HOSTS` file:

```sh
# Local developer known_hosts for GitHub port 443 and custom corporate SSH port
ssh-keyscan -p 443 ssh.github.com >> ~/.ssh/known_hosts
ssh-keyscan -p 2222 git.corp.internal >> ~/.ssh/known_hosts

# CI runner with pinned host keys
ssh-keyscan -p 443 ssh.github.com > "$RUNNER_TEMP/pb_known_hosts"
export SSH_KNOWN_HOSTS="$RUNNER_TEMP/pb_known_hosts"
```

---

## 3. Private Stateless Module Proxies & Air-Gapped CI

Configure an internal module proxy mirror with fallback to direct Git origins on `404` / `410`, while bypassing the proxy for internal modules:

```yaml title="pb/config.yaml"
proxy: https://pb-proxy.corp.internal,direct
noproxy: github.com/acme-internal/*,git.corp.internal/*
```

For completely air-gapped CI stages, pre-warm and verify `PBCACHE` once while online, then run checks and code generation with all module and plugin network traffic disabled:

```sh
# Stage 1 (online cache warm)
PBCACHE=/cache/pb pb dep download --locked
PBCACHE=/cache/pb pb dep verify

# Stage 2 (strictly offline / air-gapped)
PBCACHE=/cache/pb PBPROXY=off PBPLUGINPULL=never pb lint --locked
PBCACHE=/cache/pb PBPROXY=off PBPLUGINPULL=never pb breaking --locked --against main
PBCACHE=/cache/pb PBPROXY=off PBPLUGINPULL=never pb generate --locked
```

### Stateless HTTPS Proxy Wire Contract

`pb` does not require a proprietary server. Any static object store or reverse proxy can implement its read-only HTTPS module proxy protocol (authenticated via host-exact `.netrc` Basic credentials when private):

- **Case escaping**: Uppercase ASCII letters `A`–`Z` in both `<module-path>` and `<version>` are encoded as `!<lower>` (for example `Acme` -> `!acme`), producing `<esc-path>` and `<esc-ver>`.
- **Endpoints**:

  | Method & Path | Response & Semantics |
  | :--- | :--- |
  | `GET <base>/<esc-path>/@v/list` | Newline-separated list of known SemVer tags. |
  | `GET <base>/<esc-path>/@v/<esc-ver>.info` | JSON metadata object (`Version`, `Time`) for the requested release or pseudo-version. |
  | `GET <base>/<esc-path>/@v/<esc-ver>.mod` | Must return `200 OK` with bytes **identical** to `pb.yaml` inside `.zip` (recorded in `pb.lock` `modfile: sha256:<hex>`), or canonical `module: <path>\n` (with `pb.lock` `modfile` omitted) when synthesized for a raw `.proto` repository. |
  | `GET <base>/<esc-path>/@v/<esc-ver>.zip` | Canonical store/deflate Unix-attribute ZIP archive (`<= 500 MiB` total content, with clean relative UTF-8 `/` paths free of `.`/`..`, control bytes, Windows-illegal characters, trailing dots/spaces, reserved device names, and Unicode simple-case-folding collisions). |
  | `GET <base>/<esc-path>/@v/<esc-ver>.prov` | Optional detached provenance envelope (`application/vnd.pb.provenance.v1+json`) carrying `git-signed-tag` or `git-signed-commit` evidence. HTTP `404`/`410` indicates no detached provenance (see sample below and [Provenance Spec](../specs/provenance.md)). |
  | `GET <base>/<esc-path>/@latest` | JSON metadata for the highest available release version (or fallback pseudo-version). |

  Unknown envelope or entry fields fail closed, while unrecognized `evidence[].type` entries are ignored. Example `GET https://pb-proxy.corp.internal/github.com/acme/common/@v/v1.3.0.prov` response (`Content-Type: application/vnd.pb.provenance.v1+json`, canonical standard Base64 Git objects):

  ```json
  {
    "formatVersion": 1,
    "evidence": [
      {
        "type": "git-signed-tag",
        "objectFormat": "sha1",
        "tag": "<base64-raw-signed-git-tag-object>",
        "commit": "<base64-raw-git-commit-object>",
        "treePath": ["<base64-raw-ancestor-git-tree-object>"]
      }
    ]
  }
  ```

- **Fallback & redirects**: `PBPROXY` entries execute left-to-right, falling through to the next entry **only** on HTTP `404` or `410` for `list`, `.info`, `.mod`, `.zip`, and `@latest` (never on TLS, transport, `5xx`, digest, or provenance errors, and redirects are bounded and HTTPS-only).
- **Archive manifest & digest**: `pb` verifies every `.zip` identically whether served by a proxy or `direct` Git by hashing `pb-module-manifest/v1\n` followed by sorted `<mode> <sha256-or-oid-hex> <path>\n` lines (`100644`/`100755` regular files, unfollowed `120000` symlinks, `160000` gitlinks) into `h1:<standard-base64-sha256>`.
- **Local `PBCACHE` layout**: Content-addressed module artifacts are stored at `<cache>/<esc-path>/@v/<esc-ver>.<safe-digest>.<kind>`.

---

## 4. Private OCI Plugin Registries

`pb generate`, `pb dep {tidy, update, outdated, download}`, `pb plugin {build, push}`, and `pb migrate` authenticate to private OCI registries (`ghcr.io`, AWS ECR, GCP Artifact Registry, Azure ACR, Harbor, Artifactory, or internal `registry.corp.internal:5000`) via an environment-aware keychain:

1. `DOCKER_AUTH_CONFIG` (inline Docker `config.json` JSON string, ideal for CI secrets)
2. `$DOCKER_CONFIG/config.json` (default `~/.docker/config.json`), including `credsStore` and registry-scoped `credHelpers` (`docker-credential-ecr-login`, `docker-credential-gcloud`, `docker-credential-acr-env`, `docker-credential-osxkeychain`, etc.)
3. `REGISTRY_AUTH_FILE`, `$XDG_RUNTIME_DIR/containers/auth.json`, and `$XDG_CONFIG_HOME/containers/auth.json` (Podman / `skopeo` / `buildah` login stores)

```sh
# CI inline registry auth without writing ~/.docker/config.json
export DOCKER_AUTH_CONFIG=$(printf '{"auths":{"ghcr.io":{"auth":"%s"}}}' "$(printf '%s:%s' "$ACTOR" "$GH_TOKEN" | base64 -w0)")
pb dep download --locked
```

### Controlling Registry Pulls (`--plugin-pull` / `PBPLUGINPULL`)

Control when `pb generate` contacts OCI registries (precedence: `--plugin-pull` > `PBPLUGINPULL` > `pb/config.yaml` `plugin_pull`):

- **`if-not-present` (default)**: Reuses verified digests already cached under `PBCACHE`, pulling only missing images.
- **`always`**: Always queries the registry tag endpoint to check digest freshness before running (note that a re-tagged digest still fails closed against `pb.lock` until explicitly rotated with `pb dep update <ref>`).
- **`never`**: Strictly offline. Fails closed if the pinned image digest or required provenance carrier is not already present in `PBCACHE`.

```yaml title="pb/config.yaml"
plugin_pull: never
```

```sh
# Override pull policy per invocation
pb generate --locked --plugin-pull never
pb generate --locked --plugin-pull always
```

### Publishing and Consuming a Private OCI Plugin

Build and push a multi-platform plugin image without a Docker daemon:

```sh
pb plugin push ghcr.io/acme/protoc-gen-acme:v1.0.0 \
  --entrypoint /protoc-gen-acme \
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
