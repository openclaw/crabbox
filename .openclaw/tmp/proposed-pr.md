fix: wait for coordinator cooldown before retrying a run finish

## What Problem This Solves

A command can finish successfully while the coordinator is briefly overloaded. The CLI uses all three recording attempts in half a second, even when the coordinator asks it to retry in five seconds.

## User Impact

The CLI can return the original command status when recording recovers within the retry budget. It still fails visibly if it cannot confirm the exact signed receipt.

## Why This Change Was Made

I kept the three-attempt limit, 60-second deadline, 250 ms fallback, and exact-payload checks. The finish loop now observes the longer cooldown from submission or readback, using the existing eight-second header cap. No configuration, credential, or receipt-format changes.

## Evidence

I ran both CLI builds against a loopback coordinator with a five-second overload. Main returned 7 after 0.505 s of retries; the fix verified the receipt on the second attempt and returned 0. A command exiting 23 still returned 23. With persistent 503s, both a missing commit and a lost acknowledgement returned 7; original-pin recovery returned 0 without rerunning either command. The targeted Go regression failed on main and passed on the fix.

Thanks @daniel-lxs for the report and reproduction context.

## Work sessions

Linked for team reference; these sessions aren’t public.

- [Original discussion with @daniel-lxs](https://team.openclaw.ai/chat/roboclaw/~key/task-chase-2-flaky-gateway-restart-tests-sf6c4c96c)
- [Implementation and verification](https://team.openclaw.ai/chat/roboclaw/~key/dashboard/31d8321d-e225-4bd8-9f2e-e2221bd6187f)
