{
  lib,
  buildGoModule,
}:
buildGoModule {
  pname = "slim-kitten";
  version = "0.2.0";

  src = ./.;

  # No third-party dependencies.
  vendorHash = null;

  # Pure Go, statically linked: no glibc in the runtime closure.
  env.CGO_ENABLED = "0";

  # buildGoModule already passes -trimpath.
  ldflags = [
    "-s"
    "-w"
  ];

  meta = {
    description = "Small dependency-free client for kitty's remote control protocol";
    homepage = "https://sw.kovidgoyal.net/kitty/";
    license = lib.licenses.mit;
    mainProgram = "slim-kitten";
    platforms = lib.platforms.unix;
  };
}
