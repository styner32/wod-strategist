# Analysis Feedback

## Invariants

- `analysis_feedback` is append-only. Edits and undo insert a revision with the
  same `feedback_key`; they never update or delete an earlier event.
- The server captures `original_prediction`. Clients may submit only the
  structured correction, optional note, consent, and optional completed debug
  re-analysis reference.
- Production `analysis_results` and `chunk_analysis_results` are immutable with
  respect to feedback. Legacy mobile endpoints return the production rows. The separate whole-session re-analysis `/apply` action can replace those rows; it is not a feedback mutation. See [video-analysis.md](video-analysis.md#whole-workout-re-analysis--apply-workflow).
- Chunk feedback targets `chunk_analysis_results.id`, and the chunk must match
  the owned `session_id` and `profile_id` exactly.
- `client_request_id` is required for every create, edit, and retraction and is
  unique per profile. Reusing it with different content returns `409`.
- PATCH and DELETE append revision `expected_revision + 1`; stale revisions
  return `409`. PATCH may change `category` within the same revision chain.
- Notes are limited to 500 characters.

## Correction values

- Targets: `session`, `chunk`.
- Categories: `session_accuracy`, `movement`, `activity`, `fatigue`, `other`.
- Activity: `exercise`, `walking`, `rest_setup`, `not_exercise`, `unknown`.
- Fatigue: `fatigued`, `not_fatigued`, `walking_rest`, `unknown`.
- Movement names use the existing custom movement validation: maximum 100
  characters and safe prompt characters. They do not need to belong to the
  movement suggestion list.

## Feedback use and consent

- The analysis pipeline does not derive cross-session movement hints from
  feedback. Session-specific corrections remain available for re-analysis.
- `consent_to_improve` is for separately reviewed offline evaluation.
  It does not trigger automatic training.
