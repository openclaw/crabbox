package cli

import "path"

// Keep the artifact and its private pins on the same persistent filesystem.
// A tmpfs /tmp loses bytes at boot and cannot hard-link to the disk cache.
const nativeRuntimeCacheRootScript = `set -eu
umask 077
[ -n "$HOME" ] && [ -d "$HOME" ] && [ -O "$HOME" ] || exit 74
[ "$((0$(stat -Lc %a -- "$HOME") & 0022))" = 0 ] || exit 74
cache="$HOME/.crabbox-runtime-cache"
if [ ! -e "$cache" ] && [ ! -L "$cache" ]; then mkdir -m 700 -- "$cache" || [ -d "$cache" ]; fi
[ -d "$cache" ] && [ ! -L "$cache" ] && [ -O "$cache" ] && [ "$(stat -c %a -- "$cache")" = 700 ] || exit 74
`

func nativeRuntimeCacheProbeScript(r *remoteNativeRuntime) string {
	directory := shellQuote(path.Dir(r.path))
	return nativeRuntimeCacheRootScript + `miss() { printf 'CBX-CACHE-MISS\n'; exit 0; }
[ -f "$cache/artifact" ] && [ ! -L "$cache/artifact" ] && [ -O "$cache/artifact" ] || miss
directory=` + directory + `
mkdir -m 700 -- "$directory" || exit 74
printf %s ` + shellQuote(r.nonce) + ` >"$directory/.nonce"
if ln -- "$cache/artifact" "$directory/crabbox" &&
   [ -f "$directory/crabbox" ] && [ ! -L "$directory/crabbox" ] && [ -O "$directory/crabbox" ] &&
   [ "$(stat -c %a -- "$directory/crabbox")" = 500 ]; then
  digest=
  if command -v sha256sum >/dev/null 2>&1; then digest=$(sha256sum -- "$directory/crabbox")
  elif command -v shasum >/dev/null 2>&1; then digest=$(shasum -a 256 -- "$directory/crabbox"); fi
  digest=${digest#\\}
  if [ "${digest%% *}" = ` + shellQuote(r.identity.SHA256) + ` ]; then
    ` + r.command("identity") + `
    exit $?
  fi
fi
` + nativeRuntimeRemovePathScript(r.path, r.nonce) + `
miss
`
}

func nativeRuntimeCachePublishScript(r *remoteNativeRuntime) string {
	return nativeRuntimeCacheRootScript +
		"ln -- " + shellQuote(r.path) + " " + shellQuote(path.Dir(r.path)+"/cache.part") + "\n" +
		"mv -fT -- " + shellQuote(path.Dir(r.path)+"/cache.part") + " \"$cache/artifact\"\n"
}
