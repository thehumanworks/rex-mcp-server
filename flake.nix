{
  # Best effort: written without a Nix installation at hand. The first
  # `nix build` fails with a hash mismatch for the Go dependencies; copy the
  # hash Nix prints into vendorHash below and build again.
  description = "rex-mcp-server: an MCP server that drives the Rex terminal multiplexer through the rex CLI";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "aarch64-darwin"
        "x86_64-darwin"
        "aarch64-linux"
        "x86_64-linux"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      version = "0.1.0-${self.shortRev or self.dirtyShortRev or "dirty"}";
    in
    {
      packages = forAllSystems (
        pkgs:
        let
          # go.mod asks for Go 1.27; use that toolchain when the channel has it.
          buildGoModule = pkgs.buildGo127Module or pkgs.buildGoModule;
          rex-mcp = buildGoModule {
            pname = "rex-mcp";
            inherit version;
            src = pkgs.lib.cleanSource ./.;
            vendorHash = pkgs.lib.fakeHash;
            # No subPackages: every package is built and tested, and only
            # cmd/rex-mcp produces a binary. The integration test skips when
            # no Rex server answers, which is always the case in the sandbox.
            ldflags = [
              "-s"
              "-w"
              "-X main.version=${version}"
            ];
            meta = {
              description = "MCP server for the Rex terminal multiplexer";
              homepage = "https://github.com/thehumanworks/rex-mcp-server";
              mainProgram = "rex-mcp";
            };
          };
        in
        {
          inherit rex-mcp;
          default = rex-mcp;
        }
      );

      apps = forAllSystems (pkgs: {
        default = {
          type = "app";
          program = pkgs.lib.getExe self.packages.${pkgs.stdenv.hostPlatform.system}.rex-mcp;
        };
      });

      checks = forAllSystems (pkgs: {
        build = self.packages.${pkgs.stdenv.hostPlatform.system}.rex-mcp;
      });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            (pkgs.go_1_27 or pkgs.go)
            pkgs.gopls
            pkgs.gotools
            pkgs.gnumake
          ];
        };
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt-rfc-style);
    };
}
