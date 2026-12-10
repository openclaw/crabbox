if [ "${TMPDIR+x}" != x ] && [ "$(/usr/bin/id -un)" = {{user}} ]; then
  case "$PWD/" in
    {{workRoot}}/*)
      if [ ! -L .crabbox ] && [ ! -L .crabbox/runs ] && [ ! -L .crabbox/runs/tmp ] &&
         (umask 077 && /usr/bin/mkdir -p -- .crabbox/runs &&
          /usr/bin/install -d -m 0700 -- .crabbox/runs/tmp); then
        export TMPDIR="$PWD/.crabbox/runs/tmp"
      fi
      ;;
  esac
fi
