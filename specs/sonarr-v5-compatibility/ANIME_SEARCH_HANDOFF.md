# Sonarr v5 anime episode fallback

Implementation handoff, 2026-12-13. Proposed opt-in feature, not current behavior.

Restore the add-and-search workflow for completed anime: when Sonarr's season
search finds nothing, give each still-missing monitored episode one automatic
search. Keep Sonarr responsible for selecting and grabbing releases.

## What happened

- November 27, v5.0.0.3041: adding *Ameku M.D.: Doctor Detective* with Search
  for Missing selected produced one S01 search and zero downloads for 12 episodes.
  *I Saved Myself with a Potion!* behaved similarly, but searching episode 1
  directly found a release. Wanted > Search Selected was a working workaround.
- December 13, v5.0.0.3119: *Busou Shinki* reproduced the problem. At 15:10:43
  CET `MissingEpisodeSearch` reported 12 episodes, searched S01, logged no
  results and finished in 0.6 seconds. Another missing search repeated S01 at
  15:11:37. Separate `EpisodeSearch` commands starting at 15:11:53 produced
  individual S01E01 through S01E12 queries. These were not automatic fallback.

[Sonarr's season search](https://github.com/Sonarr/Sonarr/blob/v5.0.0.3119/src/NzbDrone.Core/IndexerSearch/ReleaseSearchService.cs#L410-L459)
skips the episode loop if every episode has an air date no later than 24 hours
from now. The result count does not influence that decision. See merged
[#8833](https://github.com/Sonarr/Sonarr/pull/8833) and unmerged
[#8512](https://github.com/Sonarr/Sonarr/pull/8512).

An open and closed issue search on 2026-12-13 found no exact report for the
missing fallback on add. The closest, [#6495](https://github.com/Sonarr/Sonarr/issues/6495),
is closed and covers broader anime season search improvements. The author of
#8833 explicitly considered falling back when no pack was accepted, but chose
the air-date rule to keep indexer request volume predictable.

All four automatic Newznab indexers had Anime Standard Format Search disabled.
Without a season title alias, [request generation](https://github.com/Sonarr/Sonarr/blob/v5.0.0.3119/src/NzbDrone.Core/Indexers/Newznab/NewznabRequestGenerator.cs#L449-L487)
can then produce no requests. The active indexer count does not prove traffic.
Enabling that option can improve season queries but cannot restore fallback.

## First decision: can the observer prove the trigger?

Inspect read-only command, episode, queue and history evidence on an isolated
v5 instance. Determine whether a completed automatic search can be tied to an
exact series and season, distinguished from cancellation or indexer failure,
and shown to have produced no grab or individual searches. Check what survives
between scans. A missing file, an empty queue or a completed command alone
does not establish this. Global missing searches may cover multiple series.

If evidence is ambiguous, skip and explain why. If the API cannot support this
reliably, propose an explicit operator-selected season action for review instead
of scanning the entire missing backlog or requiring a production log mount.

## Proposed behavior

- Default off, v5 only, separate from cleanup and replacement-search permission.
  Respect dry-run and existing scope. No required deployment changes.
- Start with monitored anime seasons above zero, fully aired with known dates.
  Wait for queue/history propagation. Exclude any episode with a file, grab,
  active download, pending import, recent individual search or uncertain coverage.
  Recheck immediately before submission. Skip incomplete reads and outages.
- Submit a single episode ID per `EpisodeSearch`. Verify that Sonarr actually
  queries that episode; batching the season risks recreating the original issue.
  Never remove, blocklist, change monitoring or bypass Sonarr's release policy.
- Reuse [shared budgets and persistent intent](../../docs/POLICY.md#budgets-and-uncertain-outcomes)
  (defaults: one mutation per scan, five per rolling hour). Deduplicate by
  instance and episode across overlapping searches and restarts. Persist a
  cooldown and cap attempts. Never replay an uncertain submission. A new scan
  or the observer's own command must not rearm the fallback.
- Review `searchDecision` and `search` in [verify.go](../../internal/service/verify.go).
  The current replacement path follows verified unusable-download removal.
  This case may have no download ID at all. Give it a separate eligibility
  decision and durable identity; do not fabricate a cleanup operation.

## Evidence before enabling

On an isolated v5 instance, reproduce the 12-episode case. Show dry-run reasons
without writes, then correlate a permitted single-ID command with an episode
query. Report submission, grab and import separately. Show that a late pack,
manual episode search, restart and exhausted budget prevent duplicate work.
Confirm v4 and disabled deployments retain their current behavior. Record the
build, redacted evidence and any trigger limitations before proposing activation.
