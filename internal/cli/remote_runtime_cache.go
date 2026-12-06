package cli

import (
	"path"

	"github.com/openclaw/crabbox/internal/remoteruntime"
)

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
	return nativeRuntimeCacheRootScript + nativeRuntimeCacheProbeBody(r, shellQuote(path.Dir(r.path)))
}

func nativeRuntimeCacheProbeBody(r *remoteNativeRuntime, directory string) string {
	return `miss() { printf 'CBX-CACHE-MISS\n'; exit 0; }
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
    "$directory/crabbox" ` + shellQuote(remoteruntime.Command) + ` identity
    exit $?
  fi
fi
` + nativeRuntimeRemoveDirectoryScript(`"$directory"`, r.nonce) + `
miss
`
}

// The optimistic digest is used only on its matching architecture. A different
// architecture reports a miss, then follows normal artifact selection/upload.
func nativeRuntimeCacheDiscoveryScript(r *remoteNativeRuntime) string {
	return `architecture=$(uname -m)
printf '%s\n' "$architecture"
if command -v gzip >/dev/null 2>&1; then printf 'gzip\n'; else printf 'raw\n'; fi
` + nativeRuntimeCacheRootScript + `printf '%s\n' "$cache"
if [ "$architecture" != x86_64 ]; then printf 'CBX-CACHE-MISS\n'; exit 0; fi
` + nativeRuntimeCacheProbeBody(r, `"$cache/crabbox-runtime-`+r.nonce+`"`)
}

func nativeRuntimeCachePublishScript(r *remoteNativeRuntime) string {
	return nativeRuntimeCacheRootScript +
		"ln -- " + shellQuote(r.path) + " " + shellQuote(path.Dir(r.path)+"/cache.part") + "\n" +
		"mv -fT -- " + shellQuote(path.Dir(r.path)+"/cache.part") + " \"$cache/artifact\"\n"
}
