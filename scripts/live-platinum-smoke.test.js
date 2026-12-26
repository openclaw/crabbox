import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { spawnSync } from "node:child_process";
import test from "node:test";
import { writeExecutable } from "./test-support/smoke-fixtures.mjs";

const repoRoot = path.resolve(import.meta.dirname, "..");

function setupFakeCrabbox() {
	const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-platinum-live-smoke-"));
	const calls = path.join(dir, "calls.log");
	const state = path.join(dir, "lease.state");
	const fakeCrabbox = path.join(dir, "crabbox");
	writeExecutable(
		fakeCrabbox,
		`#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
printf '%s sync_delete=%s base=%s\\n' "$1" "\${CRABBOX_SYNC_DELETE:-}" "\${CRABBOX_PLATINUM_BASE_URL:-}" >>"${calls}.env"
case "$1" in
  config)
    printf '{"provider":"platinum","platinum":{"baseUrl":"%s"}}\\n' "\${FAKE_CRABBOX_BASE_URL-https://api.platinum.dev}"
    ;;
  doctor)
    if [[ -n "\${FAKE_CRABBOX_DOCTOR_OUTPUT:-}" ]]; then
      printf '%s\\n' "\${FAKE_CRABBOX_DOCTOR_OUTPUT}" >&2
      exit 1
    fi
    if [[ "\${FAKE_CRABBOX_FAIL_DOCTOR:-0}" == "1" ]]; then
      printf 'forbidden api key\\n' >&2
      exit 1
    fi
    printf '{"ok":true,"provider":"platinum"}\\n'
    ;;
  run)
    if [[ "$*" == *"V1_OK"* ]]; then
      if [[ -n "\${FAKE_CRABBOX_INITIAL_PREFLIGHT_OUTPUT:-}" ]]; then
        printf '%s\\n' "\${FAKE_CRABBOX_INITIAL_PREFLIGHT_OUTPUT}" >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_BEFORE_CREATE:-0}" == "1" ]]; then
        printf 'unauthorized api key\\n' >&2
        exit 1
      fi
      invocation="$*"
      requested_slug=""
      # The lease lifetime the allocation would request: --ttl, else the caller's CRABBOX_TTL, else 30m.
      requested_ttl="\${CRABBOX_TTL:-30m}"
      while [[ "$#" -gt 0 ]]; do
        case "$1" in
          --slug)
            requested_slug="\${2:-}"
            shift 2
            ;;
          --ttl)
            requested_ttl="\${2:-}"
            shift 2
            ;;
          *)
            shift
            ;;
        esac
      done
      if [[ "\${FAKE_CRABBOX_CREATE_RESPONSE_LOST:-0}" == "1" || "\${FAKE_CRABBOX_CREATE_REJECTED:-0}" == "1" ]]; then
        printf 'provisioning provider=platinum template=pt-base ttl=1800s\\n' >&2
        if [[ "\${FAKE_CRABBOX_CREATE_REJECTED:-0}" == "1" ]]; then
          printf 'platinum POST /v1/sandboxes?wait_for_state=running&wait_timeout_ms=60000 failed: 403 Forbidden: api key lacks sandbox access (platinum status=403 code=forbidden)\\n' >&2
          exit 1
        fi
        if [[ "\${FAKE_CREATE_LANDED:-0}" == "1" ]]; then
          printf 'crabbox-%s-a1b2c3\\n' "$(basename "$PWD")" >"${state}.lost"
        fi
        printf 'platinum POST: request timed out\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_UNCLAIMED:-0}" == "1" ]]; then
        printf 'created provider=platinum sandbox=sbx_test lease=pt_sbx_test\\n' >&2
        printf 'platinum cleanup failed for sandbox sbx_test; delete it in the Platinum dashboard or wait for its TTL: unavailable\\n' >&2
        exit 1
      fi
      ttl_seconds=0
      rest="$requested_ttl"
      while [[ "$rest" =~ ^([0-9]+)([hms])(.*)$ ]]; do
        case "\${BASH_REMATCH[2]}" in
          h) ttl_seconds=$((ttl_seconds + BASH_REMATCH[1] * 3600)) ;;
          m) ttl_seconds=$((ttl_seconds + BASH_REMATCH[1] * 60)) ;;
          s) ttl_seconds=$((ttl_seconds + BASH_REMATCH[1])) ;;
        esac
        rest="\${BASH_REMATCH[3]}"
      done
      printf 'ttl_seconds=%s\\n' "$ttl_seconds" >>"${calls}.ttl"
      printf '%s\\n' "$requested_slug" >"${state}"
      if [[ "\${FAKE_CRABBOX_NO_SANDBOX_ID:-0}" != "1" ]]; then
        printf 'created provider=platinum sandbox=sbx_test lease=pt_sbx_test\\n' >&2
      fi
      if [[ -n "\${FAKE_CRABBOX_INITIAL_OUTPUT:-}" ]]; then
        printf '%s\\n' "\${FAKE_CRABBOX_INITIAL_OUTPUT}" >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_INITIAL:-0}" == "1" ]]; then
        printf 'unexpected create failure\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_INITIAL_WORKLOAD:-0}" == "1" ]]; then
        printf 'platinum workload started handle=p_test\\n' >&2
        printf 'cat: proof.txt: Permission denied\\n' >&2
        printf 'platinum run summary sync=12ms command=40ms total=1.2s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","exitCode":1,"runStatus":"failed","errorKind":"command-exit"}\\n' >&2
        printf 'platinum run exited 1\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_INITIAL_SYNC_TIMEOUT:-0}" == "1" ]]; then
        printf 'platinum PUT: context deadline exceeded\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","syncMs":120000,"commandMs":0,"exitCode":1,"runStatus":"timed-out","errorKind":"timeout"}\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_INITIAL_START_DEADLINE:-0}" == "1" ]]; then
        printf 'platinum run summary sync=12ms command=30.001s total=31s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","syncMs":12,"commandMs":30001,"exitCode":1,"runStatus":"timed-out","errorKind":"timeout"}\\n' >&2
        printf 'platinum run failed: platinum POST: context deadline exceeded\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_INITIAL_ADMISSION:-0}" == "1" ]]; then
        printf 'platinum run summary sync=12ms command=30ms total=1.1s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","exitCode":1,"runStatus":"failed","errorKind":"provider-error"}\\n' >&2
        printf 'platinum run failed: platinum POST /v1/sandboxes/sbx_test/processes?resume=true failed: 429 Too Many Requests: process limit reached (platinum status=429 code=rate_limited)\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_ECHO_COMMAND:-0}" == "1" ]]; then
        # A CLI that echoes the command text on both streams but never runs the workload.
        printf '%s\\n' "$invocation"
        printf '%s\\n' "$invocation" >&2
      elif [[ "\${FAKE_CRABBOX_STDERR_TO_STDOUT:-0}" == "1" ]]; then
        printf 'PLATINUM_SMOKE_STDOUT\\nPLATINUM_SMOKE_STDERR\\nPLATINUM_SMOKE_V1_OK\\n'
      elif [[ "\${FAKE_CRABBOX_SWAP_STREAMS:-0}" == "1" ]]; then
        printf 'PLATINUM_SMOKE_STDOUT\\nPLATINUM_SMOKE_V1_OK\\n' >&2
        printf 'PLATINUM_SMOKE_STDERR\\n'
      else
        printf 'PLATINUM_SMOKE_STDOUT\\n'
        printf 'PLATINUM_SMOKE_STDERR\\n' >&2
        printf 'PLATINUM_SMOKE_V1_OK\\n'
      fi
      printf '{"provider":"platinum","leaseId":"pt_sbx_test","syncSkipped":%s,"exitCode":0,"runStatus":"succeeded"}\\n' "\${FAKE_CRABBOX_INITIAL_SYNC_SKIPPED:-false}" >&2
    elif [[ "$*" == *"V2_OK"* ]]; then
      test -f "${state}"
      if [[ "\${FAKE_CRABBOX_FAIL_REUSE_WORKLOAD:-0}" == "1" ]]; then
        printf 'platinum workload started handle=p_test\\n' >&2
        printf 'cat: proof.txt: Permission denied\\n' >&2
        printf 'disk quota exceeded; 429 retries in the workload log\\n' >&2
        printf 'platinum run summary sync=12ms command=40ms total=0.4s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","exitCode":1,"runStatus":"failed","errorKind":"command-exit"}\\n' >&2
        printf 'platinum run exited 1\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_REUSE_SYNC_TIMEOUT:-0}" == "1" ]]; then
        printf 'platinum PUT: context deadline exceeded\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","syncMs":120000,"commandMs":0,"exitCode":1,"runStatus":"timed-out","errorKind":"timeout"}\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_REUSE_START_DEADLINE:-0}" == "1" ]]; then
        printf 'platinum run summary sync=120ms command=30.001s total=31s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","syncMs":120,"commandMs":30001,"exitCode":1,"runStatus":"timed-out","errorKind":"timeout"}\\n' >&2
        printf 'platinum run failed: platinum POST: context deadline exceeded\\n' >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_REUSE_WORKLOAD_TIMEOUT:-0}" == "1" ]]; then
        printf 'platinum workload started handle=p_test\\n' >&2
        printf 'platinum run summary sync=120ms command=3.001s total=3.4s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","syncMs":120,"commandMs":3001,"exitCode":1,"runStatus":"timed-out","errorKind":"timeout"}\\n' >&2
        printf 'platinum run failed: platinum process p_test timed out: context deadline exceeded\\n' >&2
        exit 1
      fi
      if [[ "\${CRABBOX_SYNC_DELETE:-}" == "false" ]]; then
        printf 'platinum run summary sync=120ms command=30ms total=0.4s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","syncMs":120,"commandMs":30,"exitCode":1,"runStatus":"failed","errorKind":"command-exit"}\\n' >&2
        printf 'platinum run exited 1\\n' >&2
        exit 1
      fi
      if [[ -n "\${FAKE_CRABBOX_REUSE_START_ANSWER:-}" ]]; then
        printf 'platinum run summary sync=120ms command=30ms total=0.4s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_01AB429CD","exitCode":1,"runStatus":"failed","errorKind":"provider-error"}\\n' >&2
        printf 'platinum run failed: platinum POST /v1/sandboxes/sbx_01AB429CD/processes?resume=true failed: %s\\n' "\${FAKE_CRABBOX_REUSE_START_ANSWER}" >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_REUSE_ADMISSION:-0}" == "1" ]]; then
        printf 'sync complete in 120ms\\n' >&2
        printf 'platinum run summary sync=120ms command=30ms total=0.4s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","exitCode":1,"runStatus":"failed","errorKind":"provider-error"}\\n' >&2
        printf 'platinum run failed: platinum POST /v1/sandboxes/sbx_test/processes?resume=true failed: 429 Too Many Requests: process limit reached (platinum status=429 code=rate_limited)\\n' >&2
        exit 1
      fi
      if [[ -n "\${FAKE_CRABBOX_REUSE_OUTPUT:-}" ]]; then
        printf '%s\\n' "\${FAKE_CRABBOX_REUSE_OUTPUT}" >&2
        exit 1
      fi
      if [[ -n "\${FAKE_CRABBOX_REUSE_RUN_STDERR_FILE:-}" ]]; then
        printf 'sync complete in 120ms\\n' >&2
        printf 'platinum run summary sync=120ms command=2.1s total=2.5s exit=1\\n' >&2
        printf '{"provider":"platinum","leaseId":"pt_sbx_test","exitCode":1,"runStatus":"failed","errorKind":"provider-error"}\\n' >&2
        cat "\${FAKE_CRABBOX_REUSE_RUN_STDERR_FILE}" >&2
        exit 1
      fi
      if [[ "\${FAKE_CRABBOX_FAIL_REUSE_TRANSPORT:-0}" == "1" ]]; then
        printf 'platinum GET /v1/auth/me: dial tcp: connection refused\\n' >&2
        exit 1
      fi
      printf 'PLATINUM_SMOKE_V2_OK\\n'
      printf '{"provider":"platinum","leaseId":"%s","syncSkipped":%s,"exitCode":0,"runStatus":"succeeded"}\\n' "\${FAKE_CRABBOX_REUSE_LEASE:-pt_sbx_test}" "\${FAKE_CRABBOX_REUSE_SYNC_SKIPPED:-false}" >&2
    elif [[ "$*" == *"EXIT_23"* ]]; then
      test -f "${state}"
      if [[ "\${FAKE_CRABBOX_EXPIRE_BEFORE_TEARDOWN:-0}" == "1" ]]; then
        : >"${state}.expired"
      fi
      printf 'PLATINUM_SMOKE_EXIT_23\\n'
      printf '{"provider":"platinum","leaseId":"pt_sbx_test","syncSkipped":true,"exitCode":23,"runStatus":"failed","errorKind":"%s"}\\n' "\${FAKE_CRABBOX_EXIT_KIND:-command-exit}" >&2
      exit 23
    else
      printf 'unexpected run command\\n' >&2
      exit 64
    fi
    ;;
  cleanup)
    test -f "${state}"
    printf 'skip sandbox=sbx_test lease=pt_sbx_test reason=idle timeout not reached\\n' >&2
    ;;
  status)
    test -f "${state}"
    printf '{"id":"pt_sbx_test","slug":"%s","provider":"platinum","state":"running","ready":%s}\\n' "$(cat "${state}")" "\${FAKE_CRABBOX_STATUS_READY:-true}"
    ;;
  list)
    if [[ -f "${state}" && ! -f "${state}.expired" ]]; then
      printf '[{"provider":"platinum","slug":"%s","state":"running"}]\\n' "$(cat "${state}")"
    elif [[ "\${FAKE_CRABBOX_FAIL_EMPTY_LIST:-0}" == "1" ]]; then
      printf 'inventory unavailable\\n' >&2
      exit 1
    else
      printf '[]\\n'
    fi
    ;;
  claims)
    if [[ "\${FAKE_CRABBOX_FAIL_CLAIMS:-0}" == "1" ]]; then
      printf 'claims unavailable\\n' >&2
      exit 1
    fi
    if [[ -f "${state}" ]]; then
      printf '{"version":1,"source":"local-claims","claims":[{"leaseId":"pt_sbx_test","slug":"%s","provider":"platinum"}],"problems":[]}\\n' "$(cat "${state}")"
    else
      printf '{"version":1,"source":"local-claims","claims":[],"problems":[]}\\n'
    fi
    ;;
  stop)
    if [[ "\${FAKE_CRABBOX_FAIL_STOP:-0}" == "1" ]]; then
      printf 'transient stop failure\\n' >&2
      exit 1
    fi
    rm -f "${state}"
    ;;
  *)
    printf 'unexpected command %s\\n' "$1" >&2
    exit 64
    ;;
esac
`,
	);
	const curlCalls = path.join(dir, "curl.log");
	writeExecutable(
		path.join(dir, "curl"),
		`#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${curlCalls}"
config="$(cat)"
case "$config" in
  *"Authorization: Bearer "*) ;;
  *) printf 'missing authorization config\\n' >&2; exit 7 ;;
esac
if [[ -n "\${FAKE_CURL_EXPECT_KEY:-}" && "$config" != "header = \\"Authorization: Bearer \${FAKE_CURL_EXPECT_KEY}\\"" ]]; then
  printf '{"error":"unauthorized","code":"unauthorized"}\\n401'
  exit 0
fi
case "$*" in
  *"/v1/sandboxes?"*)
    if [[ "\${FAKE_CURL_LIST_FAIL:-0}" == "1" ]]; then
      printf '{"error":"unavailable"}\\n503'
      exit 0
    fi
    other='{"id":"sbx_other","name":"crabbox-pt-live-other-d4e5f6","state":"running","metadata":{"crabbox.provider":"platinum"}}'
    if [[ -f "${state}.lost" ]]; then
      printf '{"rows":[%s,{"id":"sbx_lost","name":"%s","state":"running","metadata":{"crabbox.provider":"platinum"}}],"has_more":false}\\n200' "$other" "$(cat "${state}.lost")"
    else
      printf '{"rows":[%s],"has_more":false}\\n200' "$other"
    fi
    exit 0
    ;;
  *"/v1/sandboxes/sbx_lost")
    if [[ -f "${state}.lost" ]]; then
      printf '{"id":"sbx_lost","state":"running"}\\n200'
    else
      printf '{"error":"sandbox not found","code":"sandbox_not_found"}\\n404'
    fi
    exit 0
    ;;
esac
if [[ -f "${state}.expired" ]]; then
  printf '{"error":"sandbox not found","code":"sandbox_not_found"}\\n404'
elif [[ -n "\${FAKE_CURL_SANDBOX_ANSWER:-}" ]]; then
  printf '%s' "\${FAKE_CURL_SANDBOX_ANSWER}"
elif [[ -f "${state}" || "\${FAKE_CURL_SANDBOX_PRESENT:-0}" == "1" ]]; then
  printf '{"id":"sbx_test","state":"running"}\\n200'
elif [[ "\${FAKE_CURL_SPACED_JSON:-0}" == "1" ]]; then
  printf '{\\n  "error": "sandbox not found",\\n  "code": "sandbox_not_found"\\n}\\n404'
else
  printf '{"error":"sandbox not found","code":"sandbox_not_found"}\\n404'
fi
`,
	);
	return { dir, calls, curlCalls, state, fakeCrabbox };
}

test("requires explicit live opt-in before mutation", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_test",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /classification=environment_blocked reason=set_CRABBOX_LIVE=1/);
	assert.equal(fs.existsSync(fake.calls), false);
});

test("requires platinum provider filter before mutation", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "smolvm",
			PLATINUM_API_KEY: "pt_live_test",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /classification=environment_blocked reason=set_CRABBOX_LIVE_PROVIDERS=platinum/);
	assert.equal(fs.existsSync(fake.calls), false);
});

test("classifies missing key as environment blocked before mutation", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			CRABBOX_PLATINUM_API_KEY: "",
			PLATINUM_API_KEY: "",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /classification=environment_blocked reason=missing_platinum_api_key/);
	assert.equal(fs.existsSync(fake.calls), false);
});

test("classifies doctor auth failure before creating a sandbox", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_test",
			FAKE_CRABBOX_FAIL_DOCTOR: "1",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /classification=environment_blocked reason=doctor_failed/);
	assert.equal(fs.existsSync(fake.state), false);
	assert.doesNotMatch(fs.readFileSync(fake.calls, "utf8"), /^run --provider platinum /m);
});

test("runs retained reuse lifecycle and verifies cleanup", () => {
	const fake = setupFakeCrabbox();
	const secret = "pt_live_secret_value";
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: path.relative(repoRoot, fake.fakeCrabbox),
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: secret,
			CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /classification=live_platinum_smoke_passed/);
	assert.match(result.stdout, /cleanup=confirmed provider=platinum slug=pt-live-/);
	for (const step of ["doctor", "create_sync_run", "status_wait", "list", "cleanup_dry_run", "reuse_sync_run", "exit_propagation", "stop_confirmed", "provider_absence_confirmed"]) {
		assert.match(result.stdout, new RegExp(`^step=${step} status=pass$`, "m"));
	}
	assert.doesNotMatch(result.stdout + result.stderr, new RegExp(secret));
	assert.equal(fs.existsSync(fake.state), false);
	const calls = fs.readFileSync(fake.calls, "utf8");
	assert.match(calls, /^doctor --provider platinum --json$/m);
	assert.match(calls, /^run --provider platinum --keep --slug pt-live-/m);
	assert.match(calls, /^status --provider platinum --id pt-live-.* --wait --json$/m);
	assert.match(calls, /^run --provider platinum --id pt-live-.* --no-sync --timing-json -- /m);
	assert.match(calls, /^stop --provider platinum pt-live-/m);
	assert.match(calls, /^cleanup --provider platinum --dry-run$/m);
	assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	const curlCalls = fs.readFileSync(fake.curlCalls, "utf8");
	assert.match(curlCalls, /\/v1\/sandboxes\/sbx_test$/m);
	assert.doesNotMatch(curlCalls, new RegExp(secret));
});

test("binds teardown checks to the endpoint the CLI resolved", () => {
	const fake = setupFakeCrabbox();
	const env = {
		...process.env,
		PATH: `${fake.dir}:${process.env.PATH}`,
		CRABBOX_BIN: path.relative(repoRoot, fake.fakeCrabbox),
		CRABBOX_LIVE: "1",
		CRABBOX_LIVE_PROVIDERS: "platinum",
		PLATINUM_API_KEY: "pt_live_secret_value",
		CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
		FAKE_CRABBOX_BASE_URL: "https://platinum.example.test",
	};
	delete env.CRABBOX_PLATINUM_BASE_URL;
	delete env.PLATINUM_BASE_URL;
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], { cwd: repoRoot, env, encoding: "utf8" });

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /^endpoint=https:\/\/platinum\.example\.test$/m);
	const curlCalls = fs.readFileSync(fake.curlCalls, "utf8");
	assert.match(curlCalls, /https:\/\/platinum\.example\.test\/v1\/sandboxes\/sbx_test$/m);
	assert.doesNotMatch(curlCalls, /api\.platinum\.dev/);
	const seen = fs.readFileSync(`${fake.calls}.env`, "utf8").trim().split("\n").filter((l) => !l.startsWith("config "));
	assert.ok(seen.length > 0);
	for (const line of seen) assert.match(line, / base=https:\/\/platinum\.example\.test$/);
});

test("stops before mutation when the CLI cannot report its endpoint", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: path.relative(repoRoot, fake.fakeCrabbox),
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_secret_value",
			FAKE_CRABBOX_BASE_URL: "",
		},
		encoding: "utf8",
	});

	assert.notEqual(result.status, 0);
	assert.match(result.stdout, /classification=diagnostic_only reason=endpoint_unresolved/);
	const calls = fs.readFileSync(fake.calls, "utf8");
	assert.doesNotMatch(calls, /^(doctor|run|stop) /m);
});

function runSmoke(fake, extraEnv) {
	const env = {
		...process.env,
		PATH: `${fake.dir}:${process.env.PATH}`,
		CRABBOX_BIN: path.relative(repoRoot, fake.fakeCrabbox),
		CRABBOX_LIVE: "1",
		CRABBOX_LIVE_PROVIDERS: "platinum",
		CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
		...extraEnv,
	};
	for (const [k, v] of Object.entries(extraEnv)) if (v === undefined) delete env[k];
	return spawnSync("bash", ["scripts/live-platinum-smoke.sh"], { cwd: repoRoot, env, encoding: "utf8" });
}

test("accepts any JSON encoding of the provider's absence response", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CURL_SPACED_JSON: "1" });

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	assert.match(result.stdout, /classification=live_platinum_smoke_passed/);
});

test("checks teardown with the same trimmed key the CLI resolves", () => {
	const fake = setupFakeCrabbox();
	const secret = "pt_live_secret_value";
	const result = runSmoke(fake, {
		CRABBOX_PLATINUM_API_KEY: "   ",
		PLATINUM_API_KEY: ` ${secret}\t`,
		FAKE_CURL_EXPECT_KEY: secret,
	});

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	assert.doesNotMatch(result.stdout + result.stderr, new RegExp(secret));
	assert.doesNotMatch(fs.readFileSync(fake.curlCalls, "utf8"), new RegExp(secret));
});

test("treats a blank first key and no fallback as a missing key", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { CRABBOX_PLATINUM_API_KEY: "  ", PLATINUM_API_KEY: undefined });

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /classification=environment_blocked reason=missing_platinum_api_key/);
	assert.equal(fs.existsSync(fake.calls) ? fs.readFileSync(fake.calls, "utf8") : "", "");
});

test("does not pass while the provider still reports the sandbox", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_test",
			CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
			FAKE_CURL_SANDBOX_PRESENT: "1",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 1);
	assert.doesNotMatch(result.stdout, /classification=live_platinum_smoke_passed/);
	assert.match(result.stdout, /classification=diagnostic_only reason=lease_cleanup_unconfirmed/);
	assert.match(result.stderr, /provider_check sandbox=sbx_test result=present_or_unknown/);
});

test("checks the provider for a sandbox left by a failed initial run", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_test",
			CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
			FAKE_CRABBOX_FAIL_INITIAL: "1",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 1);
	assert.match(result.stdout, /classification=diagnostic_only reason=initial_run_failed/);
	assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
});

test("cleans up a lease left by a failed initial run", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_test",
			CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
			FAKE_CRABBOX_FAIL_INITIAL: "1",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 1);
	assert.match(result.stdout, /classification=diagnostic_only reason=initial_run_failed/);
	assert.equal(fs.existsSync(fake.state), false);
	assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
});

test("preserves an auth blocker when no lease was created", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_test",
			CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
			FAKE_CRABBOX_FAIL_BEFORE_CREATE: "1",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /classification=environment_blocked reason=initial_run_failed/);
	assert.equal(fs.existsSync(fake.state), false);
	assert.doesNotMatch(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum /m);
});

test("fails after three targeted cleanup attempts", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_test",
			CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
			FAKE_CRABBOX_FAIL_INITIAL: "1",
			FAKE_CRABBOX_FAIL_STOP: "1",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 1);
	assert.match(result.stderr, /cleanup=failed provider=platinum .* attempts=3/);
	const stopCalls = fs
		.readFileSync(fake.calls, "utf8")
		.split("\n")
		.filter((line) => line.startsWith("stop --provider platinum pt-live-"));
	assert.equal(stopCalls.length, 3);
	const recover = result.stderr.match(/^recover: lease state kept in (\S+); retry with: \(cd (\S+) && XDG_STATE_HOME=(\S+) \S+ stop --provider platinum --platinum-base-url https:\/\/api\.platinum\.dev --id pt-live-\S+\)$/m);
	assert.ok(recover, result.stderr);
	assert.ok(fs.existsSync(recover[2]), "the smoke repository was deleted");
	assert.equal(recover[3], path.join(recover[1], "state"));
	assert.doesNotMatch(result.stderr, /send DELETE/);
	fs.rmSync(recover[1], { recursive: true, force: true });
});

test("names the endpoint, and never the key, in the printed stop command", () => {
	const fake = setupFakeCrabbox();
	const secret = "pt_live_secret_value";
	const result = runSmoke(fake, {
		PLATINUM_API_KEY: secret,
		FAKE_CRABBOX_BASE_URL: "https://platinum.example.test/",
		FAKE_CRABBOX_FAIL_INITIAL: "1",
		FAKE_CRABBOX_FAIL_STOP: "1",
	});

	assert.equal(result.status, 1);
	const recover = result.stderr.match(/^recover: lease state kept in (\S+); retry with: \(cd \S+ && XDG_STATE_HOME=\S+ \S+ stop --provider platinum --platinum-base-url https:\/\/platinum\.example\.test --id pt-live-\S+\)$/m);
	assert.ok(recover, result.stderr);
	assert.doesNotMatch(result.stdout + result.stderr, new RegExp(secret));
	fs.rmSync(recover[1], { recursive: true, force: true });
});

test("names the unclaimed sandbox when allocation rollback fails", () => {
	const fake = setupFakeCrabbox();
	const secret = "pt_live_secret_value";
	const result = runSmoke(fake, {
		PLATINUM_API_KEY: secret,
		FAKE_CRABBOX_BASE_URL: "https://platinum.example.test",
		FAKE_CRABBOX_FAIL_UNCLAIMED: "1",
		FAKE_CURL_SANDBOX_PRESENT: "1",
	});

	assert.equal(result.status, 1);
	assert.match(result.stdout, /classification=diagnostic_only reason=initial_run_failed/);
	assert.match(result.stderr, /^cleanup=failed provider=platinum slug=pt-live-\S+ attempts=3$/m);
	assert.match(
		result.stderr,
		/^recover: no lease claim exists for slug=pt-live-\S+, so crabbox stop cannot resolve it; delete sandbox=sbx_test in the Platinum dashboard, or send DELETE https:\/\/platinum\.example\.test\/v1\/sandboxes\/sbx_test with the same API key$/m,
	);
	assert.doesNotMatch(result.stderr, /retry with:|lease state kept/);
	assert.doesNotMatch(result.stdout + result.stderr, new RegExp(secret));
	assert.match(fs.readFileSync(fake.calls, "utf8"), /^claims list --json$/m);
});

test("offers both recoveries when the lease claims cannot be read", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, {
		PLATINUM_API_KEY: "pt_live_secret_value",
		FAKE_CRABBOX_FAIL_INITIAL: "1",
		FAKE_CRABBOX_FAIL_STOP: "1",
		FAKE_CRABBOX_FAIL_CLAIMS: "1",
	});

	assert.equal(result.status, 1);
	const recover = result.stderr.match(/^recover: lease state kept in (\S+); retry with: .* stop --provider platinum --platinum-base-url https:\/\/api\.platinum\.dev --id pt-live-\S+\)$/m);
	assert.ok(recover, result.stderr);
	assert.match(
		result.stderr,
		/^recover: the lease claims could not be read; if that retry cannot resolve slug=pt-live-\S+; delete sandbox=sbx_test in the Platinum dashboard, or send DELETE https:\/\/api\.platinum\.dev\/v1\/sandboxes\/sbx_test with the same API key$/m,
	);
	fs.rmSync(recover[1], { recursive: true, force: true });
});

test("names a sandbox whose create response was lost and reports unconfirmed teardown", () => {
	const fake = setupFakeCrabbox();
	const secret = "pt_live_secret_value";
	const result = runSmoke(fake, {
		PLATINUM_API_KEY: secret,
		FAKE_CRABBOX_BASE_URL: "https://platinum.example.test",
		FAKE_CRABBOX_CREATE_RESPONSE_LOST: "1",
		FAKE_CREATE_LANDED: "1",
	});

	assert.equal(result.status, 1);
	assert.match(result.stdout, /classification=diagnostic_only reason=create_outcome_unknown/);
	assert.match(result.stdout, /^provider_check name=crabbox-pt-live-\S+-\* sandbox=sbx_lost result=listed$/m);
	assert.match(result.stderr, /^cleanup=failed provider=platinum slug=pt-live-\S+ attempts=3$/m);
	assert.match(
		result.stderr,
		/^recover: no lease claim exists for slug=pt-live-\S+, so crabbox stop cannot resolve it; delete sandbox=sbx_lost in the Platinum dashboard, or send DELETE https:\/\/platinum\.example\.test\/v1\/sandboxes\/sbx_lost with the same API key$/m,
	);
	assert.doesNotMatch(result.stdout + result.stderr, /sbx_other/);
	assert.doesNotMatch(result.stdout + result.stderr, new RegExp(secret));
	assert.doesNotMatch(fs.readFileSync(fake.curlCalls, "utf8"), new RegExp(secret));
});

test("does not confirm teardown when a lost create is not listed", () => {
	for (const [extra, lead] of [
		[{}, /the create response was lost and no sandbox named crabbox-pt-live-\S+-\* is listed yet/],
		[{ FAKE_CURL_LIST_FAIL: "1" }, /the create response was lost and the sandbox inventory could not be read/],
	]) {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, {
			PLATINUM_API_KEY: "pt_live_secret_value",
			FAKE_CRABBOX_BASE_URL: "https://platinum.example.test",
			FAKE_CRABBOX_CREATE_RESPONSE_LOST: "1",
			...extra,
		});

		assert.equal(result.status, 1, result.stdout + result.stderr);
		assert.match(result.stdout, /classification=diagnostic_only reason=create_outcome_unknown/);
		assert.match(result.stderr, /^cleanup=unconfirmed provider=platinum slug=pt-live-\S+ reason=create_outcome_unknown$/m);
		const recover = result.stderr.match(/^recover: (.*); check the Platinum dashboard for a sandbox named crabbox-pt-live-\S+-\* and delete it there, or send DELETE https:\/\/platinum\.example\.test\/v1\/sandboxes\/<id> with the same API key$/m);
		assert.ok(recover, result.stderr);
		assert.match(recover[1], lead);
	}
});

test("keeps an explicit create rejection a pre-allocation blocker", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_CREATE_REJECTED: "1" });

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /classification=environment_blocked reason=initial_run_failed/);
	assert.doesNotMatch(result.stderr, /cleanup=|recover:/);
	assert.doesNotMatch(fs.existsSync(fake.curlCalls) ? fs.readFileSync(fake.curlCalls, "utf8") : "", /\/v1\/sandboxes\?/);
});

test("fails the smoke when the reused workload check fails", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_FAIL_REUSE_WORKLOAD: "1" });

	assert.equal(result.status, 1, result.stdout + result.stderr);
	assert.match(result.stdout, /classification=diagnostic_only reason=reuse_workload_failed/);
	assert.doesNotMatch(result.stdout, /environment_blocked/);
	assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
	assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	assert.doesNotMatch(result.stderr, /cleanup=failed/);
});

test("fails the smoke when the initial workload check fails", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_FAIL_INITIAL_WORKLOAD: "1" });

	assert.equal(result.status, 1, result.stdout + result.stderr);
	assert.match(result.stdout, /classification=diagnostic_only reason=initial_workload_failed/);
	assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
	assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
});

for (const step of ["initial", "reuse"]) {
	test(`classifies a 429 on the ${step} process start as quota blocked, not a workload failure`, () => {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, {
			PLATINUM_API_KEY: "pt_live_secret_value",
			[`FAKE_CRABBOX_FAIL_${step.toUpperCase()}_ADMISSION`]: "1",
		});

		assert.equal(result.status, 0, result.stdout + result.stderr);
		assert.match(result.stdout, new RegExp(`classification=quota_blocked reason=${step}_run_failed`));
		assert.doesNotMatch(result.stdout, /workload_failed/);
		assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
		assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	});
}

for (const step of ["initial", "reuse"]) {
	test(`keeps a ${step} sync timeout before the workload a run failure, not a workload failure`, () => {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, {
			PLATINUM_API_KEY: "pt_live_secret_value",
			[`FAKE_CRABBOX_FAIL_${step.toUpperCase()}_SYNC_TIMEOUT`]: "1",
		});

		assert.match(result.stdout, new RegExp(`^classification=\\S+ reason=${step}_run_failed$`, "m"), result.stdout + result.stderr);
		assert.doesNotMatch(result.stdout, /workload_failed/);
		assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
		assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	});
}

for (const step of ["initial", "reuse"]) {
	test(`keeps a ${step} process-start deadline without a handle a run failure`, () => {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, {
			PLATINUM_API_KEY: "pt_live_secret_value",
			[`FAKE_CRABBOX_FAIL_${step.toUpperCase()}_START_DEADLINE`]: "1",
		});

		assert.match(result.stdout, new RegExp(`^classification=\\S+ reason=${step}_run_failed$`, "m"), result.stdout + result.stderr);
		assert.doesNotMatch(result.stdout, /workload_failed/);
		assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
		assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	});
}

test("keeps a 503 stream failure diagnostic when the process stop then gets a 429", () => {
	const transcript = path.join(repoRoot, "internal/providers/platinum/testdata/stream-503-stop-429.stderr");
	assert.match(fs.readFileSync(transcript, "utf8"), /stop failed: HTTP 429, code rate_limited/);
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_REUSE_RUN_STDERR_FILE: transcript });

	assert.notEqual(result.status, 0, result.stdout + result.stderr);
	assert.match(result.stdout, /^classification=diagnostic_only reason=reuse_run_failed$/m);
	assert.doesNotMatch(result.stdout, /quota_blocked/);
	assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
	assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
});

test("reports a workload that timed out after it started as a workload failure", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_FAIL_REUSE_WORKLOAD_TIMEOUT: "1" });

	assert.equal(result.status, 1, result.stdout + result.stderr);
	assert.match(result.stdout, /classification=diagnostic_only reason=reuse_workload_failed/);
});

test("pins a 30-minute sandbox lifetime against a caller's CRABBOX_TTL=24h", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", CRABBOX_TTL: "24h", CRABBOX_MAX_TTL: "24h" });

	assert.equal(result.status, 0, result.stdout + result.stderr);
	assert.match(result.stdout, /^classification=live_platinum_smoke_passed$/m);
	assert.match(fs.readFileSync(fake.calls, "utf8"), /^run --provider platinum --keep --slug pt-live-\S+ --ttl 30m /m);
	const requested = fs.readFileSync(`${fake.calls}.ttl`, "utf8").trim().split("\n");
	assert.equal(requested.length, 1);
	const [, seconds] = requested[0].match(/^ttl_seconds=(\d+)$/);
	assert.ok(Number(seconds) > 0 && Number(seconds) <= 1800, `allocation requested ttl_seconds=${seconds}`);
});

for (const [name, env, reason] of [
	["stderr marker routed to stdout", { FAKE_CRABBOX_STDERR_TO_STDOUT: "1" }, "initial_run_proof_incomplete"],
	["stdout and stderr swapped", { FAKE_CRABBOX_SWAP_STREAMS: "1" }, "initial_run_proof_incomplete"],
	["the CLI echoes the command text but never runs it", { FAKE_CRABBOX_ECHO_COMMAND: "1" }, "initial_run_proof_incomplete"],
	["the initial run skipped its sync", { FAKE_CRABBOX_INITIAL_SYNC_SKIPPED: "true" }, "initial_timing_provider_missing"],
	["the reuse ran in another lease", { FAKE_CRABBOX_REUSE_LEASE: "pt_sbx_other" }, "reuse_run_proof_incomplete"],
	["the reuse skipped its second sync", { FAKE_CRABBOX_REUSE_SYNC_SKIPPED: "true" }, "reuse_run_proof_incomplete"],
	["exit 23 came from a provider error, not the workload", { FAKE_CRABBOX_EXIT_KIND: "provider-error" }, "exit_propagation_failed"],
	["status never reports the sandbox ready", { FAKE_CRABBOX_STATUS_READY: "false" }, null],
]) {
	test(`audit: fails when ${name}`, () => {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", ...env });

		assert.equal(result.status, 1, result.stdout + result.stderr);
		assert.doesNotMatch(result.stdout, /live_platinum_smoke_passed/);
		assert.match(result.stdout, reason ? new RegExp(`^classification=diagnostic_only reason=${reason}$`, "m") : /^classification=diagnostic_only reason=unexpected_failure_line_\d+$/m);
		assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
		assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	});
}

for (const [name, answer] of [
	["401", '{"error":"unauthorized","code":"unauthorized"}\n401'],
	["403", '{"error":"forbidden","code":"forbidden"}\n403'],
	["a bare 404", "not found\n404"],
	["a 5xx", '{"error":"unavailable","code":"unavailable"}\n503'],
]) {
	test(`audit: teardown is not confirmed when the absence check gets ${name}`, () => {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CURL_SANDBOX_ANSWER: answer });

		assert.equal(result.status, 1, result.stdout + result.stderr);
		assert.match(result.stdout, /^classification=diagnostic_only reason=lease_cleanup_unconfirmed$/m);
		assert.match(result.stderr, /^provider_check sandbox=sbx_test result=present_or_unknown$/m);
	});
}

test("audit: without a sandbox id, teardown searches by name instead of assuming absence", () => {
	const listed = setupFakeCrabbox();
	const ok = runSmoke(listed, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_NO_SANDBOX_ID: "1" });
	assert.equal(ok.status, 1, ok.stdout + ok.stderr);
	assert.match(ok.stdout, /^classification=diagnostic_only reason=sandbox_identity_missing$/m);
	assert.match(ok.stdout, /^provider_check name=crabbox-pt-live-\S+-\* result=absent$/m);
	assert.match(fs.readFileSync(listed.curlCalls, "utf8"), /\/v1\/sandboxes\?/);

	const unreadable = setupFakeCrabbox();
	const failed = runSmoke(unreadable, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_NO_SANDBOX_ID: "1", FAKE_CURL_LIST_FAIL: "1" });
	assert.equal(failed.status, 1, failed.stdout + failed.stderr);
	assert.match(failed.stderr, /^provider_check name=crabbox-pt-live-\S+-\* result=unknown$/m);
	assert.match(failed.stderr, /^cleanup=failed provider=platinum slug=pt-live-\S+ attempts=3$/m);
});

test("teardown stops a sandbox that expired before teardown while its local claim remains", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_EXPIRE_BEFORE_TEARDOWN: "1" });

	assert.equal(result.status, 0, result.stdout + result.stderr);
	assert.match(result.stdout, /^classification=live_platinum_smoke_passed$/m);
	assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
	assert.equal(fs.existsSync(fake.state), false, "the local claim was left behind");
});

test("teardown is unconfirmed while the local claim remains after the remote delete", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, {
		PLATINUM_API_KEY: "pt_live_secret_value",
		FAKE_CRABBOX_EXPIRE_BEFORE_TEARDOWN: "1",
		FAKE_CRABBOX_FAIL_STOP: "1",
	});

	assert.equal(result.status, 1, result.stdout + result.stderr);
	assert.doesNotMatch(result.stdout, /step=stop_confirmed|live_platinum_smoke_passed/);
	assert.match(result.stdout, /^classification=diagnostic_only reason=lease_cleanup_unconfirmed$/m);
	const stops = fs.readFileSync(fake.calls, "utf8").split("\n").filter((line) => line.startsWith("stop --provider platinum pt-live-"));
	assert.ok(stops.length >= 3, `only ${stops.length} stop attempts`);
	const recover = result.stderr.match(/^recover: lease state kept in (\S+); retry with: .* stop --provider platinum --platinum-base-url https:\/\/api\.platinum\.dev --id pt-live-\S+\)$/m);
	assert.ok(recover, result.stderr);
	assert.ok(fs.existsSync(recover[1]), "the smoke erased the state that still holds the claim");
	fs.rmSync(recover[1], { recursive: true, force: true });
});

test("pins sync delete for its own runs against a caller's CRABBOX_SYNC_DELETE=false", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", CRABBOX_SYNC_DELETE: "false" });

	assert.equal(result.status, 0, result.stdout + result.stderr);
	assert.match(result.stdout, /classification=live_platinum_smoke_passed/);
	const seen = fs.readFileSync(`${fake.calls}.env`, "utf8").trim().split("\n");
	assert.ok(seen.length > 0);
	for (const line of seen) assert.match(line, / sync_delete=true /);
});

for (const [name, answer, classification, status] of [
	["a 503 whose path and message contain quota-like text", "503 Service Unavailable: quota service unreachable after 429 retries, rate limit capacity insufficient (platinum status=503 code=unavailable)", "diagnostic_only", 1],
	["a 503 with code capacity", "503 Service Unavailable: no capacity for this template (platinum status=503 code=capacity)", "quota_blocked", 0],
	["a 402 usage limit", "402 Payment Required: usage limit exceeded (platinum status=402 code=usage_limit_exceeded)", "quota_blocked", 0],
	["a 500", "500 Internal Server Error: guest agent restarted (platinum status=500 code=internal)", "diagnostic_only", 1],
	[
		"a 503 capacity followed by the unknown-start recovery",
		"503 Service Unavailable: no capacity for this template (platinum status=503 code=capacity); the start outcome is unknown: Platinum may have started the command in lease pt_sbx_01AB429CD (slug pt-live-x, sandbox sbx_01AB429CD) without returning its handle, so Crabbox cannot stop it and it may still be running. Before retrying, delete the sandbox with `crabbox stop --provider platinum pt-live-x`, or list its processes with GET https://api.platinum.dev/v1/sandboxes/sbx_01AB429CD/processes and stop the running one with DELETE https://api.platinum.dev/v1/sandboxes/sbx_01AB429CD/processes/<handle>",
		"quota_blocked",
		0,
	],
	[
		"a 503 whose message contains [capacity]; but whose code is unavailable",
		"503 Service Unavailable: pool [capacity]; retry later (platinum status=503 code=unavailable); the start outcome is unknown: Platinum may have started the process in lease pt_sbx_01AB429CD (slug pt-live-x, sandbox sbx_01AB429CD) without returning its handle",
		"diagnostic_only",
		1,
	],
	[
		"a 503 whose message forges a 429 trailer",
		"503 Service Unavailable: upstream said (platinum status=429 code=rate_limited) (platinum status=503 code=unavailable)",
		"diagnostic_only",
		1,
	],
	[
		"a 500 followed by the unknown-start recovery",
		"500 Internal Server Error: guest agent restarted (platinum status=500 code=internal); the start outcome is unknown: Platinum may have started the command in lease pt_sbx_01AB429CD (slug pt-live-x, sandbox sbx_01AB429CD) without returning its handle",
		"diagnostic_only",
		1,
	],
]) {
	test(`classifies ${name} on the process start by its status and code`, () => {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_REUSE_START_ANSWER: answer });

		assert.equal(result.status, status, result.stdout + result.stderr);
		assert.match(result.stdout, new RegExp(`^classification=${classification} reason=reuse_run_failed$`, "m"));
		assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
		assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
	});
}

test("classifies a reuse failure before the workload without an API answer as diagnostic and still tears down", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_FAIL_REUSE_TRANSPORT: "1" });

	assert.equal(result.status, 1, result.stdout + result.stderr);
	assert.match(result.stdout, /^failure_phase=allocation provider_answer=$/m);
	assert.match(result.stdout, /classification=diagnostic_only reason=reuse_run_failed/);
	assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
	assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
});

{
	const failed = (detail) => `platinum run failed: ${detail}`;
	const stream = "platinum GET /v1/sandboxes/sbx_test/processes/p_test/stream failed: ";
	const kinds = {
		quota: { line: failed(`${stream}429 Too Many Requests: slow down (platinum status=429 code=rate_limited)`), answer: "429:rate_limited" },
		auth: { line: failed(`${stream}403 Forbidden: key lacks access (platinum status=403 code=forbidden)`), answer: "403:forbidden" },
		provider_other: { line: failed(`${stream}503 Service Unavailable: busy (platinum status=503 code=unavailable)`), answer: "503:unavailable" },
		connection_refused: { line: failed("platinum process p_test output stream kept dropping: platinum process stream: dial tcp: connect: connection refused"), answer: "" },
		eof: { line: failed("platinum process p_test output stream kept dropping: platinum process stream: unexpected EOF"), answer: "" },
		tls: { line: failed("platinum process p_test output stream kept dropping: tls: failed to verify certificate: x509: certificate signed by unknown authority"), answer: "" },
		unknown: { line: failed("something unexpected happened"), answer: "" },
	};
	const blocked = { quota: ["quota_blocked", 0], auth: ["environment_blocked", 0] };
	const expected = {
		preflight: { ...blocked, provider_other: ["diagnostic_only", 1], connection_refused: ["environment_blocked", 0], eof: ["diagnostic_only", 1], tls: ["environment_blocked", 0], unknown: ["diagnostic_only", 1] },
		allocation: { ...blocked, provider_other: ["diagnostic_only", 1], connection_refused: ["diagnostic_only", 1], eof: ["diagnostic_only", 1], tls: ["diagnostic_only", 1], unknown: ["diagnostic_only", 1] },
		workload: { quota: ["diagnostic_only", 1], auth: ["diagnostic_only", 1], provider_other: ["diagnostic_only", 1], connection_refused: ["diagnostic_only", 1], eof: ["diagnostic_only", 1], tls: ["diagnostic_only", 1], unknown: ["diagnostic_only", 1] },
	};
	const summary = (step) => [
		"platinum run summary sync=12ms command=2.1s total=2.5s exit=1",
		`{"provider":"platinum","leaseId":"pt_sbx_test","exitCode":1,"runStatus":"failed","errorKind":"provider-error"}`,
	].join("\n");
	const scenarios = [
		{ name: "doctor", phase: "preflight", reason: "doctor_failed", env: (out) => ({ FAKE_CRABBOX_DOCTOR_OUTPUT: out }), raw: true },
		{ name: "initial run before provisioning", phase: "preflight", reason: "initial_run_failed", env: (out) => ({ FAKE_CRABBOX_INITIAL_PREFLIGHT_OUTPUT: out }), raw: true },
		{ name: "initial run after allocation", phase: "allocation", reason: "initial_run_failed", env: (out) => ({ FAKE_CRABBOX_INITIAL_OUTPUT: `${summary()}\n${out}` }) },
		{ name: "reuse run before the workload", phase: "allocation", reason: "reuse_run_failed", env: (out) => ({ FAKE_CRABBOX_REUSE_OUTPUT: `${summary()}\n${out}` }) },
		{ name: "initial run after the workload handle", phase: "workload", reason: "initial_run_failed", env: (out) => ({ FAKE_CRABBOX_INITIAL_OUTPUT: `platinum workload started handle=p_test\n${summary()}\n${out}` }) },
		{ name: "reuse run after the workload handle", phase: "workload", reason: "reuse_run_failed", env: (out) => ({ FAKE_CRABBOX_REUSE_OUTPUT: `platinum workload started handle=p_test\n${summary()}\n${out}` }) },
	];
	for (const scenario of scenarios) {
		for (const [kind, { line, answer }] of Object.entries(kinds)) {
			const [classification, status] = expected[scenario.phase][kind];
			test(`phase table: ${scenario.name} (${scenario.phase}), ${kind} -> ${classification}`, () => {
				const fake = setupFakeCrabbox();
				const output = scenario.raw ? line.replace(/^platinum run failed: /, "") : line;
				const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", ...scenario.env(output) });

				assert.equal(result.status, status, result.stdout + result.stderr);
				assert.match(result.stdout, new RegExp(`^failure_phase=${scenario.phase} provider_answer=${answer}$`, "m"));
				assert.match(result.stdout, new RegExp(`^classification=${classification} reason=${scenario.reason}$`, "m"));
				if (scenario.phase !== "preflight") {
					assert.match(fs.readFileSync(fake.calls, "utf8"), /^stop --provider platinum pt-live-/m);
					assert.match(result.stdout, /^provider_check sandbox=sbx_test result=absent$/m);
				}
			});
		}
	}
	test("phase table: a workload exit is a workload failure before any trailer", () => {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, {
			PLATINUM_API_KEY: "pt_live_secret_value",
			FAKE_CRABBOX_REUSE_OUTPUT: [
				"platinum workload started handle=p_test",
				"platinum run summary sync=12ms command=40ms total=0.4s exit=1",
				`{"provider":"platinum","leaseId":"pt_sbx_test","exitCode":1,"runStatus":"failed","errorKind":"command-exit"}`,
				kinds.quota.line,
			].join("\n"),
		});

		assert.equal(result.status, 1, result.stdout + result.stderr);
		assert.match(result.stdout, /^classification=diagnostic_only reason=reuse_workload_failed$/m);
	});
	test("phase table: teardown that cannot be confirmed is diagnostic", () => {
		const fake = setupFakeCrabbox();
		const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CURL_SANDBOX_PRESENT: "1" });

		assert.equal(result.status, 1, result.stdout + result.stderr);
		assert.match(result.stdout, /^failure_phase=teardown provider_answer=$/m);
		assert.match(result.stdout, /^classification=diagnostic_only reason=lease_cleanup_unconfirmed$/m);
	});
}

test("strips every trailing slash from the resolved endpoint", () => {
	const fake = setupFakeCrabbox();
	const result = runSmoke(fake, { PLATINUM_API_KEY: "pt_live_secret_value", FAKE_CRABBOX_BASE_URL: "https://platinum.example.test/gateway///" });

	assert.equal(result.status, 0, result.stderr || result.stdout);
	assert.match(result.stdout, /^endpoint=https:\/\/platinum\.example\.test\/gateway$/m);
	const curlCalls = fs.readFileSync(fake.curlCalls, "utf8");
	assert.match(curlCalls, /https:\/\/platinum\.example\.test\/gateway\/v1\/sandboxes\/sbx_test$/m);
	assert.doesNotMatch(curlCalls, /gateway\/\//);
});

test("does not pass when post-stop inventory cannot be confirmed", () => {
	const fake = setupFakeCrabbox();
	const result = spawnSync("bash", ["scripts/live-platinum-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${fake.dir}:${process.env.PATH}`,
			CRABBOX_BIN: fake.fakeCrabbox,
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_PROVIDERS: "platinum",
			PLATINUM_API_KEY: "pt_live_test",
			CRABBOX_PLATINUM_CLEANUP_RETRY_DELAY_SECONDS: "0",
			FAKE_CRABBOX_FAIL_EMPTY_LIST: "1",
		},
		encoding: "utf8",
	});

	assert.equal(result.status, 1);
	assert.doesNotMatch(result.stdout, /classification=live_platinum_smoke_passed/);
	assert.match(result.stdout, /classification=diagnostic_only reason=lease_cleanup_unconfirmed/);
	assert.match(result.stderr, /cleanup=failed provider=platinum/);
});
