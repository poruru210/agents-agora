{
  description = "AgentsAgora with optional direct-message events";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
  outputs = { nixpkgs, ... }:
    let
      systems = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ];
    in {
      packages = systems (system:
        let pkgs = nixpkgs.legacyPackages.${system};
        in {
          default = pkgs.buildGoModule {
            pname = "agentsagora";
            version = "unstable";
            src = ./.;
            vendorHash = null;
            subPackages = [ "cmd/agentsagora" ];
            env.CGO_ENABLED = "0";
            meta.mainProgram = "agentsagora";
          };
        });
    };
}
