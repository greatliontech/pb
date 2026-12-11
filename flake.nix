{
  description = "Pure-Go Protocol Buffers compiler, Git module manager, linter, and codegen";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
  };

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];
      forAllSystems = nixpkgs.lib.genAttrs systems;
      mkPb =
        {
          lib,
          stdenv,
          buildGo127Module,
          installShellFiles,
        }:
        let
          canRun = stdenv.buildPlatform.canExecute stdenv.hostPlatform;
        in
        buildGo127Module (finalAttrs: {
          pname = "pb";
          version = self.shortRev or self.dirtyShortRev or "dev";

          src = self;

          vendorHash = "sha256-AT9Tg86EQhVOuq3foqYWMUj8dbCEp28X1OurLljvFgY=";

          subPackages = [ "cmd/pb" ];

          env.CGO_ENABLED = 0;

          ldflags = [
            "-s"
            "-w"
            "-X main.version=${finalAttrs.version}"
          ];

          nativeBuildInputs = lib.optionals canRun [ installShellFiles ];

          # Integration tests in internal/gen exercise Linux user namespaces and Docker.
          doCheck = false;

          postInstall = lib.optionalString canRun ''
            installShellCompletion --cmd pb \
              --bash <($out/bin/pb completion bash) \
              --zsh <($out/bin/pb completion zsh) \
              --fish <($out/bin/pb completion fish)
          '';

          doInstallCheck = canRun;
          installCheckPhase = ''
            runHook preInstallCheck
            "$out/bin/pb" version | grep -qxF "pb ${finalAttrs.version}"
            runHook postInstallCheck
          '';

          meta = {
            description = "Pure-Go Protocol Buffers compiler, Git module manager, linter, and codegen";
            homepage = "https://github.com/greatliontech/pb";
            license = lib.licenses.asl20;
            mainProgram = "pb";
            platforms = systems;
          };
        });
    in
    {
      overlays.default = final: _prev: {
        pb = final.callPackage mkPb { };
      };

      packages = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          pb = pkgs.callPackage mkPb { };
        in
        {
          inherit pb;
          default = pb;
        }
      );

      apps = forAllSystems (system: {
        default = {
          type = "app";
          program = "${self.packages.${system}.pb}/bin/pb";
          meta = self.packages.${system}.pb.meta;
        };
      });

      devShells = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        {
          default = pkgs.mkShell {
            packages = [ pkgs.go_1_27 ];
          };
        }
      );
    };
}
