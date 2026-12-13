# Limit automatic phone notifications to Decisions

This ExecPlan is a living document. Maintain it according to `.agents/PLANS.md`.

## Purpose / Big Picture

An unattended Mjolnir dashboard should send phone notifications for open Decision Cards and live forms shown under Priority → Decisions. Ordinary questions in prose, updates, and native-agent input remain visible in Activity and retain their terminal alerts.

## Progress

- [x] Traced the Decisions filters and the shared delivery ledger.
- [x] Share published form eligibility and restrict automatic phone delivery.
- [x] Run focused Go and web tests, type-check the viewer, and rebuild its embedded bundle.
- [x] Run the affected package suites and address the review finding about muted check-ins.
- [x] Rebuild and run the notification regressions on the integrated branch. Pass code review.

## Surprises & Discoveries

The daemon records both terminal alerts and phone delivery eligibility through the notification observer in `go/internal/store/database_web_push.go`. Removing Activity entries there would also remove desktop and terminal alerts. Persisted retry rows are ranked per device and session, so filtering after ranking would let an Activity retry hold up a Decision on the same device.

## Decision Log

The shared form check belongs on `wiretypes.NotificationCard`. The daemon publishes the computed form eligibility and derives Decision Card visibility from the same session snapshot. Hidden Decision Cards stay in the feed so muting preserves drafts. Review check-ins stay in Decisions and can notify the phone when muted. Muting still suppresses terminal alerts.

Persist phone eligibility alongside ledger visibility so ranking and scheduling can exclude Activity rows before selecting a delivery. The first observation by the new daemon fills the additive field. Keep receipt identities and test sends as they are.

## Outcomes & Retrospective

The Go package suites, viewer type-check, and 457 web tests passed. The final notification regressions passed after the review check-in fix and upstream merge. They cover terminal alert retention, muted review check-ins, mixed prose and form cards, retry ordering, and the upgrade from a ledger with pending phone deliveries. The integrated client and worker compile and review passed.

## Context and Orientation

`go/internal/wiretypes/runtime_feed.go` defines the published notification card. A card may contain both older completion messages and one live form. `go/internal/tui/notifications_pane.go` and `web/src/features/notifications/notificationsLogic.ts` build the two Priority views. `go/internal/store/web_push.go` turns the same published items into ledger entries. `go/internal/store/database_web_push.go` reserves and retries phone sends.

## Plan of Work

Expose the eligible form on the Go card and publish its presence in JSON. Use that method for the terminal dashboard and to classify phone entries. Have the web viewer read the published fact. Publish Decision Card visibility separately from card lifetime so clients preserve drafts and the delivery loop uses the same mute exception. Store the phone classification in the ledger and check it during enqueue, ranking, and claim. Keep the claim check against the current runtime projection so an older ledger row cannot admit a superseded item.

## Concrete Steps

From the repository root, run `go/scripts/go-dev test ./internal/wiretypes ./internal/tui ./internal/store ./internal/daemon` outside the sandbox. Run `npm --prefix web test` and `npm --prefix web run build`. Commit the rebuilt web bundle, too.

## Validation and Acceptance

After the initial ledger cutover, exercise a mixed card with a prose question and a live form, a native form, and an open Decision Card. The phone queue should admit only the live form and Decision Card. The alert ledger should still retain Activity items. An Activity retry already stored by an older daemon should neither send nor block a current Decision.

## Idempotence and Recovery

The migration adds a column with a default that keeps old automatic phone sends ineligible until republished. Reconciliation can repeat without replacing receipts or creating new item identities.

## Artifacts and Notes

The store and viewer regressions hold the mixed-card and existing-device fixtures.

## Interfaces and Dependencies

The notification card JSON carries an optional boolean for the Decisions form. Published Decision Cards carry an optional flag when hidden in Priority. The delivery ledger uses the same classification when persisting whether a card item can be sent to a phone.
