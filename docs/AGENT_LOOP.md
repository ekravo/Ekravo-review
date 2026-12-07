# Agent loop contract

Most pull requests are opened by AI coding agents, not humans. The agent opens
a PR, waits for Ekravo's review, applies the fixes, pushes, and repeats until
Ekravo says the PR is green. This document defines the contract that makes
that loop converge.

## The machine block

Every review body (and every failure notice) starts with a hidden, versioned
HTML comment. It never renders in the GitHub UI, and it leads the body so
byte-budget truncation of the human markdown cannot cut it off:

```
<!-- ekravo-review:v1
{"schema":1,"pr":42,"repo":"owner/name","head_sha":"<full 40-char sha>",
 "status":"action_required","verdict":"changes","blocking":1,
 "counts":{"high":1,"low":1},
 "coverage":{"complete":true,"truncated":false,"sections_total":2,"sections_failed":0,
             "incremental":true,"since_sha":"…","dropped":0,"inline_posted":2},
 "findings":[{"id":"f-0123456789ab","file":"a.go","line":10,"severity":"high",
              "category":"bug","blocking":true,"confidence":0.9,
              "title":"…","detail":"…","fix":"…","carried":false}],
 "resolved_since_last_round":["fp-…"]}
-->
```

Parse it by locating `<!-- ekravo-review:v1` and the next `-->`, then
JSON-decoding what is between them.

## Status: the done-condition

`status` is a closed enum. Gate on it, not on prose or emoji:

| status | meaning | agent action |
|---|---|---|
| `action_required` | blocking findings exist | fix every finding with `blocking:true`, push |
| `pass` | complete review, nothing to fix | done — merge or hand off |
| `pass_with_suggestions` | approved; notes are optional | done — **do not push commits just to address notes** |
| `incomplete` | truncated diff, unreviewed files, or failed sections | not a pass; request `@bot review` again |
| `error` | the review failed | retry |

A partial review can never report `pass`. Green on part of a diff is not green:
a hunk cut by the per-file line cap, a file dropped by the file limit, and a
file whose patch could not be read (binary, rename-only, unparsable) all set
`coverage.truncated` and force `incomplete`, and auto-merge refuses.

## Verdicts and GitHub review events

With `AUTO_APPROVE=true`:

- `approve` → APPROVE
- `suggestions` → APPROVE (non-blocking notes must not stall an agent waiting
  for approval; the body marks them non-blocking)
- `changes` → REQUEST_CHANGES

With `AUTO_APPROVE=false` every event is COMMENT; use the machine block's
`status` instead of the GitHub review state. A COMMENT review is not a decision
in GitHub's model, so branch protection that requires an approving review, and
any agent that waits for an APPROVE event, will wait forever: gate on `status`
in the review body, or on the identical `status` and `coverage` fields returned
by `GET /api/reviews` and `GET /api/reviews/{id}`.

## Findings

- `id` is line-anchored: a hash of file, line, category, and title. It is the
  display handle for a finding, and it changes when the defect moves to another
  line.
- Resolution is fingerprint-anchored, not line-anchored. A fingerprint is a
  hash of file, category, and lowercased title with no line component, so a
  push that only shifts lines does not look like a fix. Match prior rounds on
  the fingerprint; use `id` only to name a finding in prose.
- `blocking` reflects the repo's `block_on` policy. Only blocking findings
  gate the verdict; fixing non-blocking notes is optional and can attract
  fresh nits — don't loop on them.
- `carried:true` marks an open blocking finding from an earlier round that
  the new commits did not touch. Incremental re-reviews carry these forward,
  so an unrelated push cannot make an unfixed blocker disappear. A finding is
  not carried forever: if its file is deleted or renamed away it resolves, and
  a renamed file's finding follows the new path.
- `resolved_since_last_round` lists the fingerprints of prior findings this
  round no longer reports — confirmation your fixes landed. These are
  fingerprints (`fp-…`), not display `id`s (`f-…`), so compare them across
  rounds rather than against this round's finding list.

## Convergence guarantees

- A push arriving while a review is in flight is coalesced, not dropped: the
  queue runs one more review with the latest head after the current one ends.
- Reviews are pinned to the head SHA they reviewed (`head_sha` in the block,
  `commit_id` on the GitHub review). Ignore a review whose `head_sha` is not
  your current head; a newer one is coming.
- Previous rounds' reviews are kept on the PR (only a forced re-review of the
  same head replaces its predecessor), so you can diff rounds.

## Model output contract (schema validation)

Every model reply is validated at runtime before a finding is used. The
contract is two things kept in sync by a test:

- `internal/review/schema.json` — a draft 2020-12 JSON Schema document. The root
  object is the whole reply (`findings` only, `additionalProperties: false`) and
  the finding object lives in `$defs.finding` so the lenient envelope parser and
  the strict payload validator share one definition.
- `internal/review.Payload` / `FindingPayload` — the typed view the pipeline
  consumes.

`review.ValidatePayload(raw) (Payload, []error)` enforces the contract: the root
must be a JSON object (not `null`, an array, or an empty body), `findings` is
required and bounded to 8 items, and every finding must carry `file`, `line`
(integer >= 1), `severity` (critical/high/medium/low), `category`
(bug/security/performance/quality/test/docs) and `title`. `title` <= 120,
`detail` <= 1500, `fix` <= 1000 characters, `confidence` in 0..1, `file` <= 512.
Unknown keys are rejected, and **every** violation is returned with a JSON path
(`findings[0].line: must be >= 1`) rather than the first one.

Invalid output is never coerced and never partially posted. On a violation the
review makes exactly one bounded repair attempt: the model is shown its own
reply, the violation list, and the contract, and asked for corrected JSON. If
the repaired reply still fails, the review fails with the violation list, a
`status: "error"` machine block, and a `schema_rejected` review event carrying
the violations. No findings are published from a rejected payload.

The single exception is `review.ParseFindings`, the lenient envelope parser
(`{"issues":[...]}`, bare arrays, nested objects) that salvages individual
findings and drops the rest with a reason. It exists for compatibility and is
not the review pipeline's gate.
