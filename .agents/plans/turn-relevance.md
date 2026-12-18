# Score message importance and surface answers in Decisions

This living ExecPlan follows `.agents/PLANS.md`.

## Purpose / Big Picture

A person watching many sessions should see important new results in Activity and find answers to their own questions in both Activity and Decisions. A reply may also ask something back. Store a score from 0 through 5 for future filtering. There is no slider in this change.

## Progress

- [x] (2026-12-17) Trace the completed-turn assessment, notification stack and Activity feed. Split 278 real examples by session and obtain blind Sol 6.2 labels.
- [x] (2026-12-17) Compare the original rule and new judgments on development sessions with autoresearch, then evaluate the selected policy on untouched sessions.
- [x] (2026-12-17) Persist the independent judgments and carry them into Activity. Verify provider compatibility, replay and control actions.
- [x] (2026-12-17) Show the same answer in both clients' Decisions lists and verify its lifetime and text.

- [x] (2026-12-18) Replace end-of-turn delivery selection with independent message ratings after the user selected per-message delivery. Test live alerts, resumption, form submission, and independent errors.

- [x] (2026-12-18) Compare message ratings against independent Sol 6.2 labels on real sessions. Verify the selected wording with the original thresholds on a separate confirmation sample.

- [x] (2026-12-18) Reopen the answer policy with a 99% recall goal. Compare the current cutoff, a lower cutoff, and joint judgments of the human request and assistant response. Quantify the cost of persistent false answers.
- [x] Test the second fit on the remaining unseen sessions. Revisit the existing GLiDE scores after that fit misses the target.
- [x] Verify the worker's cutoff and both outputs against all 5,500 numerical records, including a JSON round trip. Check shortened requests after a proxy refusal.

## High recall experiment

The user asked to recover at least 99% of answers while minimizing false positives. Measure recall as the fraction of actual answers surfaced, and the false-positive rate as the fraction of nonanswers surfaced as answers. These affect whether an item stays in Decisions until Dismiss. Keep the end-of-turn policy for user input and actions separate.

Reuse the earlier 904 messages for development. Sample additional exchanges from top-level Mjolnir and bifrost-dev sessions, excluding the old prompts and replies. Prefer question-bearing prompts to obtain enough positive examples and spread selection across sessions. This enriches the sample for answers, so precision here may overstate precision in an ordinary feed. Only the latest human message, recent preceding replies, and the assistant message under consideration go to GLiDE. Use the same order and redaction as the worker with additional masking for replay. For each message keep the first Sol 6.2 label. Ask for a second independent judgment with reasons and obtain a third blind vote on disagreements. Report both first-pass and majority results. Keep every disagreement in the sample.

Autoresearch compared reordered evidence, different question sets, probability transforms and session-held-out calibration. Calibrate on an additional 550 messages. The first frozen rule used log odds, four context sizes and a weighted logistic fit. On 782 messages from new sessions it found 211 of 213 majority answers with 93 false positives. On 550 new exchanges from earlier sessions it found 172 of 175 with 62 false positives. Combined recall of 383/388 fell short. Counting just the first ballot it found 392/398 with 146 false positives.

Move those two samples into development and reserve a further 760 messages from 59 entirely unseen sessions for confirmation. Fit each of six folds on the other sessions, grouping by a hash of session ID. Require at least 99.5% recall on both references during development to allow for sampling variation. Of 2,786 messages, the two references identified 814 and 788 answers. Lowering the original cutoff to reach that floor produced 781 majority false positives. The best one-request fit had 454, against 472 with an extra GLiDE call. Adding question punctuation or measuring word overlap did not reliably help. Dedicated questions about repeats improved the early sample but lost that advantage near the recall floor on new exchanges.

The second frozen rule found 173/176 majority answers with 97 false positives on those 760 messages. That is 98.3% recall. The first ballot gave 175/178 with 95 false positives. Move this sample into development too. Keep 1,954 messages from 734 other exchanges for the last evaluation. They have different prompts and target replies, but their 217 sessions also contributed development data.

### Selected policy

On the expanded 3,546-message development set, keeping both existing GLiDE distributions beat changing the questions. At 99.5% recall in both references, lowering the original fixed cutoff gave 931 majority false positives. A second GLiDE request gave 606. The selected rule gave 555 and recovered 960/964 answers, or 988/992 on the first ballot with 527 false positives. These figures use predictions made with each session held out. We picked the model and cutoff on those predictions. This study prioritizes the user's 99% answer recall goal over the older 3% false-alert target for these messages. The existing thresholds for requesting user input, automatic actions and scoring importance are unchanged.

Fit a logistic model with each target equal to the mean of its original and majority labels. Weight the positive part of the log loss by three and add half the squared norm of the slopes. Use the natural logarithms of answer probability and probability of importance at least three, floored at 0.000001 and 0.05 respectively, each divided by four. Add log(1 + count) divided by three for message characters, prior replies and user characters, plus a binary question-mark feature. Count Unicode code points. Use the training folds to select a decision threshold of 0.07430436 on the weighted logistic output. Refit on development, solve for the minimum GLiDE answer probability and round the coefficients in `ImportanceScores.answerCutoff`. Cap that minimum at 0.85 to retain existing confident answers. Neither the weighted output nor the cutoff represents an estimated chance that a displayed item is correct.

Use the last projection accepted by GLiDE, which can be shorter than the original on a size retry. The worker saves the computed cutoff with the distributions so journal replay uses the same rule. Older records retain the original 0.85 cutoff. The hosted route, questions, evidence and number of calls are unchanged.

### Held-out exchanges

Freeze the rounded worker rule before comparing with the remaining labels. Of the 1,954 messages in this check, 1,791 came from Mjolnir and 163 from bifrost-dev. The first two Sol 6.2 passes disagreed 72 times. A third vote on those examples changed 33 of the first labels. These are model judgments on previously unused exchanges in familiar sessions. They do not establish a guarantee for new sessions or other providers.

| Rule | First labels, answers of 534 | False positives | Majority, answers of 515 | False positives |
| --- | ---: | ---: | ---: | ---: |
| Previous 0.85 | 369 | 0 | 368 | 1 |
| Fixed cutoff for 99% development recall | 530 | 378 | 514 | 394 |
| Fixed cutoff for 99.5% development recall | 531 | 515 | 515 | 531 |
| Worker rule | 530 | 263 | 514 | 279 |

Against the majority, the worker recovered 146 previously missed answers and retained all 368 previous true positives. Recall was 99.81%, precision 64.82% and the false-positive rate 19.39%. At identical test recall the fixed cutoff selected for 99% on development (0.039462) produced 115 more false positives. A quieter alternative that removed the intercept from the worker formula found only 507 answers with 90 false positives. We kept the frozen rule. Prompts without a question mark contributed 236 of the 279 false positives and 226 of the 514 detected answers.

The main cost is more items in Decisions until Dismiss. The Activity union of answers and substantial updates rose from 621/803 expected items with 28 false positives to 726/803 with 161 false positives. Importance alone still identified 520/663 substantial updates with 57 false positives. Across all 5,500 cases we replayed numerical inputs through Go using synthetic Unicode strings with matching lengths and punctuation. The cutoff, answer and importance matched the research calculation after journal JSON serialization.

## Current design

The user wants the answer available while the assistant is still working. The earlier turn experiments below are historical. Starting a tool, thought, plan or different reply closes a message. Opening a form or completing a turn can publish the text while allowing a continuation. The relay captures the latest user question, previous replies and the assistant message before applying the event. An update to the same transcript item reuses its first event for Activity and Dismiss. A new revision refreshes both readers without restoring a dismissed answer. A newly supplied answer in an earlier ordinary update can enter Decisions.

The worker sends only those three redacted fields to `/v1/message-relevance` and uses `go/internal/core/data/activity/message_relevance.json` for hosted and direct providers. The worker tracks each message job and the end-of-turn control check independently in its existing durable assessment system. They can finish in either order. A transient failure retries only that job. The control questions and model thresholds stay at the original version. The control check and locator both exclude the text set aside by a person answering a form.

Apply the answer cutoff above and use the highest importance level with cumulative probability at least 0.40. Show answers and scores of 3 or higher in Activity. Dismiss removes an answer from Decisions and leaves it labeled Answer in Activity until ordinary eviction, including answers scoring below 3. A first alert for an outstanding request remains independent. There is no slider yet.

## Real message evaluation

After the user approved GLiDE replay, we tested the per-message classifier on real Mjolnir and bifrost-dev conversations. We sent the redacted text of the last user message, previous replies and target message to GLiDE with storage disabled. Sol 6.2 assigned answer and importance labels independently, seeing only that prefix. Labels use 0 for no news, 1 for routine progress, 2 for a useful interim result, 3 for a substantial result, 4 for a major change or blocker and 5 for an urgent incident. The labels are model judgments. Across 272 final messages relabeled from the earlier study, 265 answer labels agreed and 223 importance scores matched exactly.

We recovered 476 messages from 273 of the 278 earlier turns and excluded five with uncertain boundaries. Development had 267 messages from 81 sessions. Testing had 209 from 52 other sessions. We also sampled one message from each of 152 more interactive sessions, excluding review jobs and muted sessions. No session crossed sets. Historical transcript reconstruction cannot reproduce every live form or streaming boundary.

Autoresearch compared full history with the first two and last two replies, different descriptions of requested information and substantive updates, and probability thresholds. It used the earlier weighted score and a 3% false-alert target for Decisions and Activity. Truncating history did not improve the baseline. Wording that distinguishes substantial analysis from routine commits in review helped importance. At the original thresholds it recovered 11 more important updates on development, with one more false positive on importance and five fewer false Activity items.

The selected threshold trial used 0.40 for answers and 0.50 for cumulative importance. On 361 messages across the two evaluation sets it found 67/82 answers with eight false positives. Seven of those came from one session with a previously answered status question. It produced seven false Activity items out of 223 negatives, slightly over 3%. We dropped the threshold changes and kept the wording from the earlier trial at the original 0.85 and 0.40 cutoffs. The 361 messages informed this choice.

We froze the wording and existing cutoffs before a separate confirmation on 276 messages from 102 additional sessions. We chose one exchange per session, favoring questions when available, and sampled up to three assistant messages per exchange. The sample contains 214 messages from Mjolnir and 62 from bifrost-dev. It measures a mix enriched for questions. Use the same examples for both policies and resample entire sessions for paired comparisons. Keep real text out of Git.

Each entry shows true positives out of the number expected, plus false positives. Error is mean absolute error on the 0–5 scale. Activity here means answers or importance of at least 3. It excludes independent requests for user input.

| Messages | Wording | Answers | Important | Activity | Error |
| --- | --- | --- | --- | --- | --- |
| Evaluation, 361 | Deployed | 52/82 + 0 | 81/111 + 6 | 102/138 + 4 | 0.391 |
| Evaluation, 361 | Revised | 57/82 + 0 | 90/111 + 8 | 104/138 + 2 | 0.296 |
| Confirmation, 276 | Deployed | 32/59 + 0 | 49/69 + 8 | 60/91 + 6 | 0.424 |
| Confirmation, 276 | Revised | 34/59 + 0 | 54/69 + 10 | 65/91 + 2 | 0.366 |

Ship the revised wording in the shared question file. On the confirmation sample Activity F1 rose from 0.764 to 0.823. The 95% paired bootstrap interval for the change was +1.0 to +11.1 percentage points over 3,000 session resamples. The intervals for answer and importance F1 individually included zero. The revised classifier still missed 25 requested answers, 13 of which reached Activity through importance. Eight of the ten overestimates of importance were actual answers, so they created no extra Activity items. Only one of 16 level-4 messages scored 4, and there were no level-5 examples in confirmation. This study cannot establish accuracy for urgent alerts.

## Earlier synthetic message experiment

Previous real-session labels applied to turns. They do not measure multiple distinct answers or the timing of an answer before a form. Autoresearch compared five question sets using 78 invented message examples, each seeing only history up to that point. The baseline found 24 of 24 answers with two false positives and 10 of 16 important messages with no false positives. Tighter wording about previously answered questions alone did not help. Adding explicit examples of impact recovered all 16 important messages but raised seven false alerts. Separating narrow factual answers from material findings brought that to 13 of 16 with one false alert. Separating action requests from information requests then reduced false answers to one. Final mean absolute score error was 0.179. These are development results on synthetic examples. They are not comparable to the held-out turn results below. No further session data was transferred for this experiment.

Two independent sets of 44 and 66 invented messages favored the initial per-message wording over the development winner. This first comparison held the thresholds fixed. Across both sets it found all 29 answers with four false positives. The development winner found 28 with six false positives. Both found all 28 important messages, with one and two false positives respectively. The simpler wording got 103 of 110 scores exactly right, with mean absolute error of 0.064 compared to 0.082. It surfaced all 49 relevant messages with no extra Activity items, compared with 49 and three extra. Its four wrong Decisions entries were all important updates. They were two status changes and two findings after requests to check or review work. The answer false-positive rate of 4/81 exceeds the 3% target. These tests give no estimate of generalization to real messages.

### Calibrating message alerts

Because false answers stay in Decisions until dismissed, rerun autoresearch with 0.85 confidence for answers. The earlier 188 invented messages now serve as calibration data. A higher threshold alone lost three answers and still produced two false alerts. Combining it with the wording that distinguishes information requests from action requests led on the weighted score (96.92 versus 95.24 for the original). Explicitly instructing GLiDE to count requests combining work with details increased false alerts on the next 74 examples. Discard that variant. Use the information wording at 0.85 and keep the same importance rule.

Each cell gives true positives out of expected, followed by false positives. The final 75 cases were unseen during selection. The score error is the mean absolute difference on the 0–5 scale.

| Synthetic messages | Wording and answer threshold | Answers | Importance ≥ 3 | Activity | Score error |
| --- | --- | --- | --- | --- | --- |
| Calibration, 188 | Original 0.50 | 53/53 + 6 | 38/44 + 1 | 82/82 + 1 | 0.128 |
| Calibration, 188 | Information 0.85 | 51/53 + 0 | 41/44 + 3 | 81/82 + 1 | 0.122 |
| Challenge, 74 | Original 0.50 | 23/23 + 5 | 18/20 + 3 | 38/38 + 1 | 0.216 |
| Challenge, 74 | Information 0.85 | 22/23 + 1 | 20/20 + 2 | 38/38 + 1 | 0.122 |
| Confirmation, 75 | Original 0.50 | 21/21 + 4 | 17/18 + 1 | 34/34 + 1 | 0.120 |
| Confirmation, 75 | Information 0.85 | 18/21 + 0 | 18/18 + 1 | 34/34 + 0 | 0.120 |

On the final set the new rule missed three requested reports or details. All three still surfaced in Activity. Favor fewer false alerts in Decisions given its persistent entries and the 3% target. These are small synthetic samples. The earlier Sol labels concern whole turns and cannot validate individual messages.

The worker now records the target transcript ID on an update when a classifier is active. Replaying old events or turning classification on later cannot enqueue previously unscored text. The user chose to keep assistant text together across progress on existing tools, including stale and unknown updates. The transcript, rating and worker context use the same boundary rule. A form can publish the reply and keep its stream open while the user considers the question. Trailing chunks and resumed provider IDs retain the same publication and dismissal across turns. Only published provider IDs need to persist after the stream closes.

Use the relay’s keyed database writer for pending ratings and published positions, keyed by transcript ID. Each pending job has an immutable snapshot of its evidence. Replacing one retry leaves the others untouched. In a synthetic backlog with 256 jobs and 3.4 KB of text per job, the previous combined record sent 1,099,728 bytes of JSON to SQLite per retry, compared with 4,296 for the keyed writer. Full checkpoints still include pending jobs so another worker can resume them.

When the user types a follow-up into a form, include those words with the original question in subsequent ratings. Keep the worker's control history separate. A resumed reply includes its earlier text from the retained conversation even across user prompts. Compare it only with other replies in the current exchange. The first time a published update becomes an answer, give it a new place in Activity even if its old place was evicted. Later revisions keep that place and any dismissal.

Run the Go tests named TestRatingRetryChangesOnlyItsOwnRowAfterUpgrade, TestGlideLiveMessagesAndForm, TestGlideFormFollowUpBeforeFirstMessageSurvivesRestart, TestGlideUnnamedMessageBoundaries, TestGlideTrailingMessageKeepsIdentity, TestGlideDisabledDoesNotBackfillMessagesOnReplay, TestGlidePublishedMessageResumesAfterReadAndNewTurn, TestGlideMessageResumesThroughToolAndRestart, TestRepliedVerdictDeliversAfterFollowUpWithoutBlockingIt, TestActivityFeedFirstAnswerReplacesEvictedUpdate and TestActivityFeedResumedMessageKeepsReadAndDismissal. Run the proxy and browser tests and verify the new route after deployment with invented messages only.

## Earlier turn design and measurements

## Surprises & Discoveries

The old attention question conflates advice and importance, excluding mixed answers. The worker's inferred input requests also enter the feed as important updates. A logged automatic follow-up can have many assistant messages after a stale user question. The first study used only the final message. A single prompted or autonomous turn may itself have several replies, so the earlier turn rule distinguishes replies in that turn from those in previous turns.

## Decision Log

Keep the control questions and their thresholds intact. Add optional distributions to the same request for compatibility with older hosted services. Keep the result of the first classification on a background-only refresh. Treat 3 (substantial result) as the initial Activity threshold, with answers independently qualifying. Score 0 for no news, 1 for routine progress, 2 for interim findings, 4 for major changes or blockers and 5 for urgent danger.

The user chose to keep each answer in Decisions until Dismiss. Persist that fact in its existing Activity row. Both clients use the same session and completion ordinal for that action and the same transcript selector for the text. Reading or evicting the Activity item does not dismiss it. After review, keep the initial alert when the worker starts waiting for input, independently of relevance. Further turns while it waits require an answer or a score of at least 3. Keep reporting relevant replies even when another open form prevents automatic control actions.

## Context and Orientation

The worker sends redacted evidence in `go/internal/worker/acp_verdict_client_glide_turn.go`. Both `services/jev-proxy/src/index.ts` and the direct providers consume `go/internal/core/data/activity/eot_glide_questions.json`. The worker journals a TurnAssessment for a completed turn. `go/internal/core/relay_snapshot_assessment.go` turns it into a stack entry with a stable reply identifier. The daemon retains those entries in `go/internal/daemon/daemon_activity_feed.go` under the session and completion ordinal. The terminal and browser each have separate lists for Decisions and Activity.

## Plan of Work

First measure answer F1 (harmonic mean of precision and recall), absolute score error and feed relevance. Use dev sessions only to select changes. Second, extend the shared questions, validation and worker projection. Replay must preserve prior decisions and allow missing new answers. Third, reuse the existing retained entry and lazy text lookup in both lists. Keep explicit forms, decision cards and work completion separate.

## Concrete Steps

From the repository root run `go/scripts/go-dev test ./internal/core ./internal/worker ./internal/daemon ./internal/tui`, then `npm --prefix services/jev-proxy test` and `npm --prefix web test` with the appropriate run filter. Run lint from go and run the proxy check and dry run before publication.

## Validation and Acceptance

Verify an answer below the threshold in both lists, a high-scoring independent update only in Activity, and an ordinary progress report in neither list. Confirm an answer can coexist with an input request and still selects the answer text. Replay old distributions and malformed responses. Measure original and chosen policies on identical held-out examples.

## Idempotence and Recovery

Use optional JSON fields. Replaying the same ordinal must never create another update. Use an isolated test instance for any executable test. Research uses read-only Mjolnir data and caches measurements under the private session keep directory. No real text belongs in Git.

## Artifacts and Notes

Only top-level mjolnir and bifrost-dev sessions qualify. Combine logged GLiDE states with reconstructed exchanges from Mjolnir transcript rows, filtered for generated prompts and redacted. Each session occurs on one side of the split. The 177 development and 101 test cases deliberately include requested information and automatic follow-ups, so rates describe this challenge set.

## Interfaces and Dependencies

Use GLiDE choice distributions for answer and importance. Expose the selected values alongside the completion message on the existing wire record. A missing classification is distinct from a measured zero.

## Outcomes & Retrospective

The selection objective assigned 40 points to answer F1, 25 to importance at 3, 20 to combined feed F1 and 15 to one minus mean absolute error divided by five. Each percentage point of answer or feed false positives above 3% cost one point. Measure relevance independently of control actions. The old inferred request rule let repeated pending decisions through even after a turn scored low. Explicit requests have their own publications.

Autoresearch on development cases measured combined F1 of 0.670 on master, 0.800 with two simple questions, 0.901 after removing the separate inferred-input trigger, 0.888 after adding detailed novelty guidance, 0.902 with explicit old-versus-fresh answer wording, and 0.908 after using cumulative probability 0.40 instead of the most likely individual score. The last two retained the novelty guidance. Use 0.50 for the binary answer. Neither the evidence nor the worker control policy changed.

In the initial final-message study on 101 held-out turns from 52 other sessions, the relevance rule went from 43 true alerts, 13 false, 22 missed to 58 true, 2 false, 7 missed (F1 0.711 to 0.928). Answers had 34 hits, 1 false, 7 missed, F1 0.895. Importance at 3 had 42 hits, 6 false, 12 missed, F1 0.824. Mean absolute score error was 0.376. The two feed errors among 36 negative turns exceed the 3% target. The sample has no level 5 labels. It cannot establish production rates. On the 54 logged cases alone relevance F1 rose from 0.679 to 0.870. The other cases used reconstructed conversation windows and empty runtime observations. Rerunning GLiDE also changed five held-out control outcomes near thresholds, none involving retries or quota. Frozen control-policy tests pass on identical probabilities.

Use the private study directory for the prompts, per-case probabilities, labels and benchmark. Run python3 bench.py dev fresh 0.5 0.4 with MJ_KEEP_DIR set to that directory to rescore the chosen cut. The single-reply questions are the exact selected wording. Worker journal tests cover mixed, silent and ordinary outcomes. Proxy tests, type checking and dry run passed.


The initial relevance numbers exclude the separate initial waiting alert. The study windows omit the open request state before each turn. Counting every inferred request as new would add 13 alerts on the held-out sample, 1 relevant and 12 below the relevance threshold, for F1 0.855. Even counting only the 12 extra negatives would give F1 0.847. These estimates exclude explicit forms and other separately published events. A request can legitimately be worth seeing without being an important update or an answer.

The daemon retention test covers individual dismissal, refresh, read, eviction, and restart. Both clients have regression tests for two answers with an unrelated important update in between. The worker tests cover the locator, automatic action suppression and replay. The user authorized deploying the shared questions after validation and push, with synthetic verification only.

## Complete turns

Review found that the last message can be a follow-up to an answer in the same turn. Count replies when the relay opens a message, reset on each prompted or autonomous turn and constrain the count to the surviving exchange. A turn with several replies passes the length of that suffix to both providers. The shared wording in `eot_multi_reply.json` applies both judgments to the whole suffix and adds a choice of which reply to display in the same request. The answer or substantive delivery keeps its own selector while the question locator still serves the request. A later change in the worker's assessment cannot retract an answer already published to Decisions.

Recovered the boundaries of the held-out examples by matching Mjolnir transcript positions and event ordinals to turn usage records. Sol 6.2 labeled the 26 multi-reply turns again, this time seeing the split and choosing a reply. Each of the 18 selected updates matched its label's message. They all happened to be last, so separate synthetic probes covered delivery before a follow-up, a middle delivery and an old answer followed by a new question. The six probes behaved as expected. On these 26 examples, mean score error fell from 0.423 to 0.346 with unchanged answer and relevance F1. No thresholds were tuned on this set.

With full-turn labels, the 101-case comparison is 43 true, 13 false, 24 missed on master (F1 0.699) and 58 true, 2 false, 9 missed for the new relevance rule (F1 0.913). Answer detection had 33 true, 2 false, 8 missed (F1 0.868). Importance at 3 had 46 true, 2 false, 14 missed (F1 0.852). Mean score error was 0.366. Both false positive rates (2/60 and 2/34) exceed the 3% target. The one newly labeled level 5 scored 3. The result measures the relevance rule and excludes the independent first alert when a session starts waiting. Exact feed volume requires prior open-request state.

## Proxy rollout and background work

The existing hosted proxy rejects an extra body field (HTTP 400 on a synthetic turn). It accepts the same reply count as a header (HTTP 200). Keep the previous JSON body and send X-MJ-Turn-Reply-Count for multi-message turns. The updated proxy adds the count to the provider state. An older response can omit the delivery distribution, just as it can omit the two relevance distributions. Direct providers receive the count in the evidence. The original control questions still see the conversation since the last human message.

Of 172 development cases with recoverable boundaries, trimming the reply list to this turn would change the evidence for 106. On the 128 single-reply turns, the full list found 33 answers with zero false alerts. Trimming it found 34 with five false alerts. The two variants differed on six control actions, including three changes from awaiting input to waiting for work. Neither changed quota or retry actions.

The completed turn owns the relevance and message. Changes to running processes or the queue can require new control decisions, including on restart. These refreshes preserve both published and unpublished ratings. Only a change to the underlying conversation resets the rating. The regression tests cover legacy responses, snapshot storage and changing inventory.

## Assistant messages and visibility

Only a turn with new assistant text can deliver a rated message. For a silent turn the authorization context still carries the earlier conversation, the list of current replies is empty and the rating is zero. Older evidence without a count retains its previous interpretation. A regression test projects the real relay events from an unnamed answer followed by a named offer and reads the answer using its opening event ordinal. The completion lookup continues to serve unnamed final replies. Browser tests verify that opening Decisions with two retained answers loads each body only as it becomes visible.

## Completed messages outlive control decisions

The user asked to fix message ownership before deciding whether to split GLiDE requests for accuracy. A form submission closes the preceding requests for input. It cannot retract delivered information. The worker can share one request, retaining the portion of the turn before the form for rating while the authorization and locator use the filtered history. When another prompt replaces a pending control decision, keep the immutable unfinished assessment in the relay database until its rating arrives. A late result can publish information only. It has no authority over the live turn. Use the publication ordinal for read acknowledgements and keep the completion ordinal for message lookup and Dismiss. Verify both event orders and restart.

## Accuracy check after separating turn ownership

Compared the combined request against separate rating and control views on 32 invented coding turns, then added five cases with a question before an answered form. No additional session text was sent. On the 37 probes the two approaches each detected all 20 answers with one false positive. Both found six of eleven important turns with no false positives at 3, and mean absolute error was 0.243. These are synthetic regression checks, separate from the session holdout.

A combined request with an inline marker selected 25 of the 26 expected deliveries. When an answered form followed the only message, an outstanding-input probability of 0.93 reopened the resolved question. Adding a runtime description of the boundary still yielded 0.985. With just the visible post-form replies the probability was 0.001. Restoring all delivered replies only for the presentation questions selected 26 of 26 messages. Split only when the two views differ, keeping ordinary turns to one call. The control view also omits the prior text tail, and the locator uses that same filtered history.

Test the final selector across every size-retry step. History shortening drops only entries before the latest user and then clips message text without deleting a slot. An older proxy can still return only legacy attention. When that result arrives after another prompt, publish the important update using its original completion even if its reply has no provider ID.
