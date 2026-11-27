# Container fallback live verification on darwin and windows

When an OCI plugin image publishes `linux/*` entries only on a macOS or Windows host (`docs/specs/generation.md` `REQ-codegen-container-and-local`), `pb` can fall back to a reachable `docker` or `podman` Linux container engine (`linux/arm64` on Apple Silicon, `linux/amd64` under WSL2). GitHub Actions' `ubuntu-latest` runner witnesses the live container arm (`PB_TEST_REQUIRE_DOCKER=1`), whereas GitHub-hosted `macos-15` has no container daemon and `windows-2025` runs a Windows-container daemon (`docs/specs/cli.md` `REQ-cli-platform-pure-go`), so live container fallback tests skip on those hosted runners while native `sandbox` (`Seatbelt` on macOS, `AppContainer` on Windows) runs demanded.

Lands: banked green test logs of `PB_TEST_REQUIRE_DOCKER=1 go test ./internal/gen/...` on a macOS host and a Windows host running Docker Desktop (containerd image store).
