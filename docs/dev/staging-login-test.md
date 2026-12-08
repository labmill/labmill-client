# Staging login test

This page is the checklist for one manual test of the account link against the Labmill staging server. Run it before a release that changes `labmill login`, the job records or the problem reports. It needs a test account on staging and a test cluster you can sign in to. Use neutral test data only.

Set the staging address for every command below (`LABMILL_ACCOUNT_URL` overrides the default `https://app.labmill.org`; plain `http` is allowed only for a loopback address):

```
export LABMILL_ACCOUNT_URL=https://<staging address>
```

## Steps

1. **Make a test account.** Sign up on the staging web app with a test email. Verify the institution email, or the account stays a guest and job records are refused (`jobs_403_guest`).
2. **Connect the computer.** Run `labmill login`. The browser opens `/connect`; press **Connect this computer**. Expected: `Connected to the Labmill account of <you>.` and `labmill whoami` names the account. Then `labmill logout` and run `labmill login --token` with a token made on the staging web app: the same result.
3. **Send one job.** Run `labmill` with the test cluster, submit one small job and wait for it to end. Within about 2 minutes the uploader sends the record. Check that `GET /api/jobs` of the staging account lists one job record (ask ops, or use the web app job list).
4. **Refuse each step on purpose.** After each case, ask ops to run `labmill status` on the server. The listed `api_rejects` must show a counter of the family named below (`login_approve_*`, `login_token_*` or `me_token_*`; ops knows the exact names), and the client must show a message the user can act on.

   | Case | How | Expected counter | Expected client text |
   |---|---|---|---|
   | Signed out | Open `/connect` signed out, press nothing | `login_approve_*` | the program says it stopped waiting, with a hint after 8 s |
   | Wrong token | `labmill login --token` with `lmt_wrong` | `login_token_*` | "not a Labmill program token" or a refusal from the server |
   | Code used twice | Open the same `/connect` approval link a second time | `login_approve_*` | a plain refusal the user can act on |
   | Too many tokens | Make 10 program tokens in a row | `login_token_*` (429) | the 429 text, asking to wait |
   | Revoked token | Revoke the program token in the web app, then end a job | `me_token_*` | the next `labmill whoami` says the token is not valid |
5. **Write down every message a first-time user cannot act on.** For each: the exact text, the step, and what the user needed to know. Fix client texts in the client (`internal/account`, `cmd/labmill/account.go`, `cmd/labmill-gui/frontend/settings.js`) and web texts in `Connect.tsx` of the platform repository.

## Done when

- Steps 1 to 4 pass.
- `funnel_counts` on staging shows `people_with_token` 1 and `jobs` 1.
- Each unclear message of step 5 is fixed or has an open item in the plan.

## Notes

- The client never writes the token to a log or to the screen. Do not paste it into an issue.
- Nothing in this test needs the real Anthropic key. Use `ANTHROPIC_API_KEY` only if you also run a chat.
- The account link is optional for users. This test does not change that: without `account.json` the client sends nothing.
