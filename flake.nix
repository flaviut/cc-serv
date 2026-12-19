{
  description = "Distributed compilation with worker-local admission";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      eachSystem = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ];
    in {
      packages = eachSystem (system:
        let pkgs = import nixpkgs { inherit system; };
        in {
          default = pkgs.buildGoModule {
            pname = "cc-serv";
            version = "0.1.0";
            src = pkgs.lib.cleanSource self;
            vendorHash = null;
            env.CGO_ENABLED = 0;
            nativeBuildInputs = [ pkgs.makeWrapper ];
            nativeCheckInputs = [ pkgs.gcc ];
            postInstall = ''
              wrapProgram $out/bin/cc-serv \
                --prefix PATH : ${pkgs.lib.makeBinPath [ pkgs.bubblewrap ]}
              install -Dm644 systemd/cc-serv.service $out/lib/systemd/user/cc-serv.service
              substituteInPlace $out/lib/systemd/user/cc-serv.service \
                --replace-fail '%h/.local/bin/cc-serv' "$out/bin/cc-serv"
            '';
            meta = {
              mainProgram = "cc-serv";
              platforms = pkgs.lib.platforms.linux;
            };
          };
        });

      homeModules.default = { config, lib, pkgs, ... }:
        let
          cfg = config.services.cc-serv;
          cc-serv = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
          ccServExe = lib.getExe cc-serv;
          # Scope the prefix to CMake; sandboxed Nix builds cannot use the user daemon.
          # Use compiler depfiles so ccache skips its own preprocessing pass on misses.
          launcher = lib.concatStringsSep ";" [
            (lib.getExe' pkgs.coreutils "env")
            "CCACHE_PREFIX=${ccServExe}"
            "CCACHE_DEPEND=1"
            (lib.getExe pkgs.ccache)
          ];
        in {
          options.services.cc-serv = {
            enable = lib.mkEnableOption "cc-serv for CMake builds";
            wakeHook = lib.mkOption {
              type = lib.types.nullOr lib.types.path;
              default = null;
              description = "Executable called with the worker URL when a compile attempt cannot reach the worker.";
            };
          };

          config = lib.mkIf cfg.enable {
            home.packages = [ cc-serv pkgs.ccache ];
            home.sessionVariables = {
              CMAKE_C_COMPILER_LAUNCHER = lib.mkDefault launcher;
              CMAKE_CXX_COMPILER_LAUNCHER = lib.mkDefault launcher;
            };

            systemd.user.services.cc-serv = {
              Unit.Description = "cc-serv compiler client";
              Service = {
                ExecStart = "${ccServExe} daemon" + lib.optionalString (cfg.wakeHook != null)
                  " -wake-hook ${lib.hm.strings.escapeSystemdExecArg cfg.wakeHook}";
                EnvironmentFile = "-%h/.config/cc-serv/environment";
                Restart = "on-failure";
                RestartSec = 1;
              };
              Install.WantedBy = [ "default.target" ];
            };
          };
        };

      devShells = eachSystem (system:
        let pkgs = import nixpkgs { inherit system; };
        in {
          default = pkgs.mkShell {
            packages = with pkgs; [ go gcc cmake ninja bubblewrap ];
          };
        });
    };
}
