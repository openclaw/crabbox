#!/usr/bin/env bash
set -Eeuo pipefail

classification="diagnostic_only"
classification_emitted=0
invocation_dir="$PWD"
repo_root=""
bin=""
smoke_root=""
smoke_repo=""
slug="pt-live-$(date -u +%Y%m%d)-$(printf '%06x%06x' "$$" "$RANDOM")"
cleanup_needed=0
create_outcome_unknown=0
nothing_allocated=0
cleanup_retry_delay="${CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS:-2}"
# The CLI's key: the first of CRABBOX_PLATINUM_API_KEY and PLATINUM_API_KEY that is not blank, trimmed (as
# platinumAPIKey does). Resolved once so the lifecycle and the teardown checks use the same credential; it is only
# ever written to curl's stdin, never to argv.
trim_value() {
  local v="$1"
  v="${v#"${v%%[![:space:]]*}"}"
  v="${v%"${v##*[![:space:]]}"}"
  printf '%s' "$v"
}
platinum_api_key="$(trim_value "${CRABBOX_PLATINUM_API_KEY:-}")"
if [[ -z "$platinum_api_key" ]]; then
  platinum_api_key="$(trim_value "${PLATINUM_API_KEY:-}")"
fi

# The adapter names a sandbox crabbox-<repository directory>-<suffix>, and the smoke repository directory is the slug,
# so a sandbox whose create response was lost can still be found by name.
sandbox_name_prefix="crabbox-$slug-"

# The lifetime of the smoke's sandbox, whatever CRABBOX_TTL the caller has set.
smoke_ttl=30m

# Replaced by the endpoint the CLI itself resolves, before anything is created.
api_base="${CRABBOX_PLATINUM_BASE_URL:-${PLATINUM_BASE_URL:-https://api.platinum.dev}}"
api_base="${api_base%/}"
sandbox_ids=()
lease_id=""
run_stdout=""
run_stderr=""
run_output=""

step_passed() {
  printf 'step=%s status=pass\n' "$1"
}

classify_and_exit() {
  trap - ERR
  if [[ $classification_emitted -ne 0 ]]; then
    exit 1
  fi
  classification_emitted=1
  classification="$1"
  reason="${2:-}"
  if [[ -n "$reason" ]]; then
    printf 'classification=%s reason=%s\n' "$classification" "$reason"
  else
    printf 'classification=%s\n' "$classification"
  fi
  case "$classification" in
    live_platinum_smoke_passed|environment_blocked|quota_blocked) exit 0 ;;
    *) exit 1 ;;
  esac
}

# The CLI closes every Platinum API error with a fixed trailer, "(platinum status=<NNN> code=<code>)". Status and
# code are read only from the last trailer on the provider-error line, never from the message before it or the
# guidance after it.
provider_trailer_re='\(platinum status=[0-9]{3} code=[a-z0-9_]*\)'

provider_answer() {
  local lines
  local line
  lines="$(grep -E "platinum [A-Z]+ /[^ ]* failed: .*$provider_trailer_re" <<<"$1" | grep -v '^warning:' || true)"
  line="$(grep -E '^platinum run failed: ' <<<"$lines" | tail -n 1 || true)"
  if [[ -z "$line" ]]; then
    line="$(head -n 1 <<<"$lines")"
  fi
  if [[ -n "$line" ]]; then
    grep -oE "$provider_trailer_re" <<<"$line" | tail -n 1 | sed -E 's/^\(platinum status=([0-9]{3}) code=([a-z0-9_]*)\)$/\1 \2/'
  fi
}

# The smoke is the guarded-live tier of the provider lifecycle contract (#948): opt-in evidence that a real sandbox
# is acquired, used and released with zero residue. A blocked classification (exit 0) is allowed only when that
# evidence never started, that is before the workload handle is reported; afterwards the smoke ran a workload and
# did not get its result, so every failure is a diagnostic failure with a nonzero exit, and teardown is still
# checked. Every failure is classified by its phase first and by the provider trailer second:
#
#   phase       when                                               provider trailer          no provider trailer
#   preflight   nothing allocated yet: endpoint, doctor, and an    429, 402, 503 capacity:   phrase table below (the
#               initial run that ends before "provisioning"        quota_blocked; 401, 403:  only phase that reads
#                                                                  environment_blocked;      phrases)
#                                                                  any other: diagnostic_only
#   allocation  an initial run from "provisioning", or a reuse     same as preflight         diagnostic_only
#               run, until the workload handle is reported
#   workload    a run after "platinum workload started handle="    diagnostic_only           diagnostic_only
#   teardown    stop, inventory and absence checks                 diagnostic_only           diagnostic_only
classify_phase_failure() {
  local phase="$1"
  local output="$2"
  local reason="$3"
  local status=""
  local code=""
  local text
  print_debug_detail "$output"
  if [[ "$phase" != teardown ]]; then
    read -r status code <<<"$(provider_answer "$output")" || true
  fi
  printf 'failure_phase=%s provider_answer=%s\n' "$phase" "${status:+$status:$code}"
  if [[ "$phase" == workload || "$phase" == teardown ]]; then
    classify_and_exit diagnostic_only "$reason"
  fi
  if [[ -n "$status" ]]; then
    case "$status:$code" in
      429:* | 402:* | 503:capacity) classify_and_exit quota_blocked "$reason" ;;
      401:* | 403:*) classify_and_exit environment_blocked "$reason" ;;
    esac
    classify_and_exit diagnostic_only "$reason"
  fi
  if [[ "$phase" != preflight ]]; then
    classify_and_exit diagnostic_only "$reason"
  fi
  # Preflight only: no API answer, so match the output by phrase, with sandbox, lease and process ids removed.
  text="$(sed -E 's/(pt_)?(sbx|p)_[A-Za-z0-9]+//g; s/(lease|slug|sandbox|handle)=[^ ]*//g' <<<"$output")"
  if grep -Eiq 'quota|capacity|admission|rate limit|too many requests|insufficient|limit exceeded' <<<"$text"; then
    classify_and_exit quota_blocked "$reason"
  fi
  if grep -Eiq 'api key|unauthorized|forbidden|connection refused|no such host|timeout|timed out|TLS|x509|certificate|authentication|permission denied' <<<"$text"; then
    classify_and_exit environment_blocked "$reason"
  fi
  classify_and_exit diagnostic_only "$reason"
}

print_debug_detail() {
  if [[ "${CRABBOX_PLATINUM_SMOKE_DEBUG:-0}" != "1" ]]; then
    return 0
  fi
  local detail="$1"
  local secret
  for secret in "${CRABBOX_PLATINUM_API_KEY:-}" "${PLATINUM_API_KEY:-}"; do
    if [[ -n "$secret" ]]; then
      detail="${detail//$secret/[redacted]}"
    fi
  done
  detail="$(printf '%s' "$detail" |
    perl -0pe 's/pt_(live|test)_[A-Za-z0-9_-]+/[redacted]/g; s/[[:space:]]+/ /g' |
    cut -c 1-800)"
  if [[ -n "$detail" ]]; then
    printf 'debug_detail=%s\n' "$detail" >&2
  fi
}

# The run's last --timing-json record says how it ended. errorKind command-exit means the workload ran and failed.
# timeout means that only when the CLI also printed "platinum workload started handle=...", which the adapter writes
# once Platinum returns the process handle: commandMs alone is not proof, because the runner times the bounded
# process-start request together with the command, so a start deadline without a handle also has commandMs > 0.
run_error_kind() {
  local record
  record="$(grep -E '^\{.*"provider":"platinum"' <<<"$1" | tail -n 1 || true)"
  if [[ -n "$record" ]]; then
    jq -r 'if type == "object" then (.errorKind // "") else "" end' <<<"$record" 2>/dev/null || true
  fi
}

# The phase a failed run reached (see classify_phase_failure).
run_phase() {
  local output="$1"
  local step="$2"
  if grep -q '^platinum workload started handle=' <<<"$output"; then
    printf 'workload\n'
  elif [[ "$step" == initial && ${#sandbox_ids[@]} -eq 0 ]] && ! grep -q '^provisioning provider=platinum ' <<<"$output"; then
    printf 'preflight\n'
  else
    printf 'allocation\n'
  fi
}

# A workload that ran and failed is diagnostic, whatever phrases it printed. Otherwise the run's phase decides. After
# the run summary line, only the CLI's own "run failed" line is classified, never the workload's output; before it,
# no workload output exists.
classify_run_failure() {
  local output="$1"
  local step="$2"
  local kind
  local phase
  kind="$(run_error_kind "$output")"
  phase="$(run_phase "$output" "$step")"
  if [[ "$kind" == "command-exit" ]] || [[ "$kind" == "timeout" && "$phase" == workload ]]; then
    print_debug_detail "$output"
    printf 'failure_phase=workload provider_answer=\n'
    classify_and_exit diagnostic_only "${step}_workload_failed"
  fi
  if grep -q '^platinum run summary ' <<<"$output"; then
    output="$(grep -E 'platinum run failed: ' <<<"$output" || true)"
  fi
  classify_phase_failure "$phase" "$output" "${step}_run_failed"
}

unexpected_failure() {
  classify_and_exit diagnostic_only "unexpected_failure_line_$1"
}

# Runs the CLI with stdout and stderr captured to separate files, never merged, so a proof marker counts only on the
# stream the workload wrote it to. Sets run_stdout and run_stderr, and run_output (both streams) for the failure
# classifier, which reads only the CLI's own messages and its timing record.
run_captured() {
  local name="$1"
  local status=0
  shift
  "$bin" "$@" >"$smoke_root/$name.stdout" 2>"$smoke_root/$name.stderr" || status=$?
  run_stdout="$(cat "$smoke_root/$name.stdout")"
  run_stderr="$(cat "$smoke_root/$name.stderr")"
  run_output="$run_stderr"$'\n'"$run_stdout"
  return "$status"
}

# Proof markers are printed by the workload as whole lines built from two words (printf "%s_%s\n" PLATINUM_SMOKE X),
# so the command text, which a CLI may echo, never contains one; a marker counts only as a whole line.
stream_has() {
  grep -qx -- "$2" <<<"$1"
}

stream_lacks() {
  ! grep -q -- "$2" <<<"$1"
}

# The run's --timing-json record, from stderr only.
timing_record() {
  grep -E '^\{.*"provider":"platinum"' <<<"$1" | tail -n 1 || true
}

need_tool() {
  if ! command -v "$1" >/dev/null 2>&1; then
    classify_and_exit environment_blocked "missing_required_tool_$1"
  fi
}

inventory_has_slug() {
  local inventory
  if ! inventory="$("$bin" list --provider platinum --json 2>/dev/null)"; then
    return 2
  fi
  if jq -e --arg slug "$slug" 'any(.[]; ((.slug // .Slug // .labels.slug // .Labels.slug // "") == $slug))' <<<"$inventory" >/dev/null 2>&1; then
    return 0
  fi
  if jq -e 'type == "array"' <<<"$inventory" >/dev/null 2>&1; then
    return 1
  fi
  return 2
}

record_sandboxes() {
  local id
  while read -r id; do
    [[ -n "$id" ]] || continue
    case " ${sandbox_ids[*]-} " in
      *" $id "*) ;;
      *) sandbox_ids+=("$id") ;;
    esac
  done < <(grep -Eo 'sandbox=sbx_[A-Za-z0-9]+' <<<"$1" | cut -d= -f2 || true)
}

provider_sandbox_absent() {
  local id="$1"
  local response
  local http_status
  local body
  if ! response="$(printf 'header = "Authorization: Bearer %s"\n' "$platinum_api_key" |
    curl -sS --max-time 30 -A crabbox-live-smoke --config - -w '\n%{http_code}' "$api_base/v1/sandboxes/$id" 2>/dev/null)"; then
    return 2
  fi
  http_status="${response##*$'\n'}"
  body="${response%$'\n'*}"
  # Decode the JSON instead of matching bytes, so any valid encoding of the same fields is accepted.
  if [[ "$http_status" == "404" ]] && jq -e 'type == "object" and .code == "sandbox_not_found"' <<<"$body" >/dev/null 2>&1; then
    return 0
  fi
  if [[ "$http_status" == "200" ]] && jq -e 'type == "object" and (.state // .status) == "deleted"' <<<"$body" >/dev/null 2>&1; then
    return 0
  fi
  return 1
}

# 0: a live sandbox named for this run is listed (recorded); 1: none is; 2: the inventory could not be read.
record_named_sandboxes() {
  local offset=0
  local page
  local response
  local http_status
  local body
  local id
  local listed=1
  for page in $(seq 1 50); do
    if ! response="$(printf 'header = "Authorization: Bearer %s"\n' "$platinum_api_key" |
      curl -sS --max-time 30 -A crabbox-live-smoke --config - -w '\n%{http_code}' "$api_base/v1/sandboxes?paginated=true&limit=200&offset=$offset" 2>/dev/null)"; then
      return 2
    fi
    http_status="${response##*$'\n'}"
    body="${response%$'\n'*}"
    if [[ "$http_status" != "200" ]] || ! jq -e 'type == "object" and (.rows | type == "array")' <<<"$body" >/dev/null 2>&1; then
      return 2
    fi
    while read -r id; do
      [[ -n "$id" ]] || continue
      listed=0
      printf 'provider_check name=%s* sandbox=%s result=listed\n' "$sandbox_name_prefix" "$id"
      record_sandboxes "sandbox=$id"
    done < <(jq -r --arg prefix "$sandbox_name_prefix" '.rows[]
      | select((.metadata["crabbox.provider"] // "") == "platinum")
      | select((.name // .metadata["crabbox.name"] // "") | startswith($prefix))
      | select(((.state // .status) // "") != "deleted")
      | .id // empty' <<<"$body")
    if ! jq -e '.has_more == true and (.rows | length) > 0' <<<"$body" >/dev/null 2>&1; then
      return "$listed"
    fi
    offset=$((offset + 200))
  done
  return 2
}

provider_confirms_absence() {
  local id
  local attempt
  local named_state
  # With no sandbox id from the CLI, absence is never assumed. It is known only when nothing was allocated (the run
  # ended before its create request, or Platinum refused the create with a 4xx); a lost create is reported by cleanup
  # as unconfirmed; otherwise the inventory is searched by this run's name, and an unreadable inventory fails.
  if [[ ${#sandbox_ids[@]} -eq 0 ]]; then
    if [[ $nothing_allocated -eq 1 || $create_outcome_unknown -eq 1 ]]; then
      return 0
    fi
    if record_named_sandboxes; then
      named_state=0
    else
      named_state=$?
    fi
    if [[ $named_state -eq 2 ]]; then
      printf 'provider_check name=%s* result=unknown\n' "$sandbox_name_prefix" >&2
      return 1
    fi
    if [[ $named_state -eq 1 ]]; then
      printf 'provider_check name=%s* result=absent\n' "$sandbox_name_prefix"
      return 0
    fi
  fi
  for id in "${sandbox_ids[@]+"${sandbox_ids[@]}"}"; do
    for attempt in $(seq 1 15); do
      if provider_sandbox_absent "$id"; then
        printf 'provider_check sandbox=%s result=absent\n' "$id"
        continue 2
      fi
      if [[ $attempt -lt 15 ]]; then
        sleep "$cleanup_retry_delay"
      fi
    done
    printf 'provider_check sandbox=%s result=present_or_unknown\n' "$id" >&2
    return 1
  done
}

stop_and_confirm() {
  local attempt
  local inventory_status
  for attempt in 1 2 3; do
    if inventory_has_slug; then
      inventory_status=0
    else
      inventory_status=$?
    fi
    if [[ $inventory_status -eq 1 ]]; then
      provider_confirms_absence
      return
    fi
    "$bin" stop --provider platinum "$slug" >/dev/null 2>&1 || true
    if [[ $attempt -lt 3 ]]; then
      sleep "$cleanup_retry_delay"
    fi
  done
  if inventory_has_slug; then
    inventory_status=0
  else
    inventory_status=$?
  fi
  [[ $inventory_status -eq 1 ]] && provider_confirms_absence
}

# 0: a local lease claim names the slug; 1: none does; 2: the claims could not be read.
lease_claim_state() {
  local claims
  if ! claims="$("$bin" claims list --json 2>/dev/null)"; then
    return 2
  fi
  if jq -e --arg slug "$slug" 'any(.claims[]; .provider == "platinum" and .slug == $slug)' <<<"$claims" >/dev/null 2>&1; then
    return 0
  fi
  if jq -e '.claims | type == "array"' <<<"$claims" >/dev/null 2>&1; then
    return 1
  fi
  return 2
}

# The one formatter for every crabbox command the smoke prints, with the same rule as the adapter's
# platinumStopCommand: a lease claim is bound to its endpoint, and the caller's environment can select another one,
# so the command always names the resolved endpoint with --platinum-base-url, the default included. It never
# carries a credential (the CLI reads the key from the environment, and the resolved endpoint has no userinfo or
# query).
stop_command() {
  printf '%q stop --provider platinum --platinum-base-url %q --id %q' "$bin" "$api_base" "$1"
}

# Without a claim, crabbox stop cannot resolve the slug: name each sandbox Platinum reported, never the key.
print_sandbox_recovery() {
  local lead="$1"
  local id
  if [[ ${#sandbox_ids[@]} -eq 0 ]]; then
    printf 'recover: %s; Platinum reported no sandbox id, so check the Platinum dashboard for a sandbox this run created\n' "$lead" >&2
    return
  fi
  for id in "${sandbox_ids[@]}"; do
    printf 'recover: %s; delete sandbox=%s in the Platinum dashboard, or send DELETE %s/v1/sandboxes/%s with the same API key\n' \
      "$lead" "$id" "$api_base" "$id" >&2
  done
}

cleanup() {
  local status=$?
  local keep_state=0
  local claim_state
  local named_state=0
  local lead
  trap - EXIT
  if [[ $cleanup_needed -eq 1 && -n "$bin" && -x "$bin" ]]; then
    if [[ $create_outcome_unknown -eq 1 ]]; then
      if record_named_sandboxes; then
        named_state=0
      else
        named_state=$?
      fi
    fi
    if ! stop_and_confirm; then
      printf 'cleanup=failed provider=platinum slug=%s attempts=3\n' "$slug" >&2
      if lease_claim_state; then
        claim_state=0
      else
        claim_state=$?
      fi
      if [[ $claim_state -ne 1 ]]; then
        keep_state=1
        # Keep the isolated lease claim, or crabbox stop could no longer resolve the slug.
        printf 'recover: lease state kept in %s; retry with: (cd %q && XDG_STATE_HOME=%q %s)\n' \
          "$smoke_root" "$smoke_repo" "$smoke_root/state" "$(stop_command "$slug")" >&2
      fi
      if [[ $claim_state -eq 1 ]]; then
        print_sandbox_recovery "no lease claim exists for slug=$slug, so crabbox stop cannot resolve it"
      elif [[ $claim_state -eq 2 ]]; then
        print_sandbox_recovery "the lease claims could not be read; if that retry cannot resolve slug=$slug"
      fi
      status=1
    elif [[ $create_outcome_unknown -eq 1 && $named_state -ne 0 ]]; then
      # Nothing found by name is not proof of absence: the create may still land, or the inventory was unreadable.
      printf 'cleanup=unconfirmed provider=platinum slug=%s reason=create_outcome_unknown\n' "$slug" >&2
      if [[ $named_state -eq 1 ]]; then
        lead="the create response was lost and no sandbox named $sandbox_name_prefix* is listed yet"
      else
        lead="the create response was lost and the sandbox inventory could not be read"
      fi
      printf 'recover: %s; check the Platinum dashboard for a sandbox named %s* and delete it there, or send DELETE %s/v1/sandboxes/<id> with the same API key\n' \
        "$lead" "$sandbox_name_prefix" "$api_base" >&2
      status=1
    fi
  fi
  if [[ -n "$smoke_root" && $keep_state -eq 0 ]]; then
    rm -rf -- "$smoke_root"
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'unexpected_failure "$LINENO"' ERR

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

if [[ "${CRABBOX_LIVE:-0}" != "1" ]]; then
  classify_and_exit environment_blocked "set_CRABBOX_LIVE=1"
fi

providers=",${CRABBOX_LIVE_PROVIDERS:-},"
if [[ "$providers" != *",platinum,"* ]]; then
  classify_and_exit environment_blocked "set_CRABBOX_LIVE_PROVIDERS=platinum"
fi

if [[ -z "$platinum_api_key" ]]; then
  classify_and_exit environment_blocked "missing_platinum_api_key"
fi

need_tool git
need_tool jq
need_tool curl

bin="${CRABBOX_BIN:-$repo_root/bin/crabbox}"
if [[ "$bin" != /* ]]; then
  bin="$invocation_dir/$bin"
fi
if [[ -z "${CRABBOX_BIN:-}" ]]; then
  mkdir -p "$(dirname "$bin")"
  go build -trimpath -o "$bin" ./cmd/crabbox
fi

smoke_root="$(mktemp -d "${TMPDIR:-/tmp}/crabbox-platinum-smoke.XXXXXX")"
smoke_repo="$smoke_root/$slug"
export XDG_STATE_HOME="$smoke_root/state"
export CRABBOX_PLATINUM_SMOKE_VALUE="forwarded-ok"
# The reuse check requires the second sync to remove stale.txt; a caller's CRABBOX_SYNC_DELETE must not override the
# fixture's sync.delete: true.
export CRABBOX_SYNC_DELETE=true

mkdir -p "$smoke_repo"
cd "$smoke_repo"
git init -q
git config user.email smoke@example.com
git config user.name "Crabbox Platinum Smoke"
cat >.crabbox.yaml <<EOF
provider: platinum
sync:
  delete: true
platinum:
  template: ${CRABBOX_PLATINUM_SMOKE_TEMPLATE:-pt-base}
  workdir: /workspace/crabbox
EOF
printf 'v1\n' >proof.txt
printf 'remove-me\n' >stale.txt
git add .crabbox.yaml proof.txt stale.txt
git commit -qm "test: seed Platinum smoke fixture"

# Bind the provider-side checks to the endpoint the CLI resolved (flag, environment or trusted user config), then
# pin the CLI to that same endpoint, so the lifecycle and the teardown verification can never reach different APIs.
if ! resolved_base="$("$bin" config show --provider platinum --json 2>/dev/null | jq -er '.platinum.baseUrl | select(type == "string" and length > 0)')"; then
  classify_and_exit diagnostic_only "endpoint_unresolved"
fi
api_base="$resolved_base"
while [[ "$api_base" == */ ]]; do
  api_base="${api_base%/}"
done
export CRABBOX_PLATINUM_BASE_URL="$api_base"
printf 'endpoint=%s\n' "$api_base"

trap - ERR
if doctor_output="$("$bin" doctor --provider platinum --json 2>&1)"; then
  doctor_status=0
else
  doctor_status=$?
fi
trap 'unexpected_failure "$LINENO"' ERR
if [[ $doctor_status -ne 0 ]]; then
  classify_phase_failure preflight "$doctor_output" "doctor_failed"
fi
step_passed doctor

cleanup_needed=1
trap - ERR
# The smoke's own sandbox lifetime is pinned, so a caller's CRABBOX_TTL (up to 24h) cannot keep it alive for long if
# teardown fails; a lower maxTTL still clamps it further.
if run_captured initial run --provider platinum --keep --slug "$slug" --ttl "$smoke_ttl" --timing-json \
  --allow-env CRABBOX_PLATINUM_SMOKE_VALUE -- \
  /bin/sh -lc 'test "$(cat proof.txt)" = v1 && test -f stale.txt && test "$CRABBOX_PLATINUM_SMOKE_VALUE" = forwarded-ok && printf "%s_%s\n" PLATINUM_SMOKE STDOUT && printf "%s_%s\n" PLATINUM_SMOKE STDERR >&2 && printf "%s_%s\n" PLATINUM_SMOKE V1_OK'; then
  run_status=0
else
  run_status=$?
fi
record_sandboxes "$run_output"
trap 'unexpected_failure "$LINENO"' ERR
if [[ $run_status -ne 0 ]]; then
  # The CLI prints the provisioning line just before POST /v1/sandboxes. A run that failed without a sandbox id
  # allocated nothing only if it ended before that line or Platinum refused the create with a 4xx; otherwise
  # Platinum may have allocated a sandbox the CLI never saw, so this is not a pre-allocation blocker.
  if [[ ${#sandbox_ids[@]} -eq 0 ]]; then
    if ! grep -q '^provisioning provider=platinum ' <<<"$run_output" ||
      grep -E "platinum POST /v1/sandboxes(\?[^ ]*)? failed: " <<<"$run_output" | grep -oE "$provider_trailer_re" | tail -n 1 | grep -q 'status=4'; then
      nothing_allocated=1
    else
      create_outcome_unknown=1
      print_debug_detail "$run_output"
      classify_and_exit diagnostic_only "create_outcome_unknown"
    fi
  fi
  classify_run_failure "$run_output" "initial"
fi
# Each marker on its own stream only: the stdout marker and V1_OK on stdout, the stderr marker on stderr.
if ! stream_has "$run_stdout" PLATINUM_SMOKE_STDOUT || ! stream_has "$run_stdout" PLATINUM_SMOKE_V1_OK ||
  ! stream_has "$run_stderr" PLATINUM_SMOKE_STDERR || ! stream_lacks "$run_stdout" PLATINUM_SMOKE_STDERR ||
  ! stream_lacks "$run_stderr" PLATINUM_SMOKE_STDOUT || ! stream_lacks "$run_stderr" PLATINUM_SMOKE_V1_OK; then
  classify_and_exit diagnostic_only "initial_run_proof_incomplete"
fi
# The CLI's own record of this run: it synced, the command exited 0, and it names the lease.
initial_timing="$(timing_record "$run_stderr")"
if ! jq -e 'type == "object" and .exitCode == 0 and .runStatus == "succeeded" and .syncSkipped == false and (.leaseId | type == "string" and length > 0)' <<<"$initial_timing" >/dev/null 2>&1; then
  classify_and_exit diagnostic_only "initial_timing_provider_missing"
fi
lease_id="$(jq -r '.leaseId' <<<"$initial_timing")"
if [[ ${#sandbox_ids[@]} -eq 0 ]]; then
  classify_and_exit diagnostic_only "sandbox_identity_missing"
fi
step_passed create_sync_run

"$bin" status --provider platinum --id "$slug" --wait --json |
  jq -e --arg slug "$slug" '.slug == $slug and .state == "running" and .ready == true' >/dev/null
step_passed status_wait
"$bin" list --provider platinum --json |
  jq -e --arg slug "$slug" 'any(.[]; ((.slug // .Slug // .labels.slug // .Labels.slug // "") == $slug))' >/dev/null
step_passed list
"$bin" cleanup --provider platinum --dry-run >/dev/null
step_passed cleanup_dry_run

printf 'v2\n' >proof.txt
printf 'second\n' >second.txt
git add proof.txt second.txt
git rm -q stale.txt
git commit -qm "test: update Platinum smoke fixture"

trap - ERR
if run_captured reuse run --provider platinum --id "$slug" --timing-json -- \
  /bin/sh -lc 'test "$(cat proof.txt)" = v2 && test -f second.txt && test ! -e stale.txt && printf "%s_%s\n" PLATINUM_SMOKE V2_OK'; then
  reuse_status=0
else
  reuse_status=$?
fi
record_sandboxes "$run_output"
trap 'unexpected_failure "$LINENO"' ERR
if [[ $reuse_status -ne 0 ]]; then
  classify_run_failure "$run_output" "reuse"
fi
# A real reuse: the same lease, a second sync that ran (not skipped), the command exited 0, and the new tree (v2,
# second.txt, no stale.txt) was what the workload saw.
if ! stream_has "$run_stdout" PLATINUM_SMOKE_V2_OK || ! stream_lacks "$run_stderr" PLATINUM_SMOKE_V2_OK ||
  ! jq -e --arg lease "$lease_id" 'type == "object" and .leaseId == $lease and .exitCode == 0 and .runStatus == "succeeded" and .syncSkipped == false' <<<"$(timing_record "$run_stderr")" >/dev/null 2>&1; then
  classify_and_exit diagnostic_only "reuse_run_proof_incomplete"
fi
step_passed reuse_sync_run

trap - ERR
if run_captured exit run --provider platinum --id "$slug" --no-sync --timing-json -- \
  /bin/sh -lc 'printf "%s_%s\n" PLATINUM_SMOKE EXIT_23; exit 23'; then
  exit_status=0
else
  exit_status=$?
fi
trap 'unexpected_failure "$LINENO"' ERR
# Exit 23 counts only as the workload's own exit: the marker on stdout, and the CLI's record of a command exit 23
# in the same lease, so no other failure that happens to exit 23 passes.
if [[ $exit_status -ne 23 ]] || ! stream_has "$run_stdout" PLATINUM_SMOKE_EXIT_23 || ! stream_lacks "$run_stderr" PLATINUM_SMOKE_EXIT_23 ||
  ! jq -e --arg lease "$lease_id" 'type == "object" and .leaseId == $lease and .exitCode == 23 and .errorKind == "command-exit"' <<<"$(timing_record "$run_stderr")" >/dev/null 2>&1; then
  classify_and_exit diagnostic_only "exit_propagation_failed"
fi
step_passed exit_propagation

if ! stop_and_confirm; then
  classify_phase_failure teardown "" "lease_cleanup_unconfirmed"
fi
cleanup_needed=0
step_passed stop_confirmed
step_passed provider_absence_confirmed
printf 'cleanup=confirmed provider=platinum slug=%s\n' "$slug"

trap - EXIT
rm -rf -- "$smoke_root"
classify_and_exit live_platinum_smoke_passed
