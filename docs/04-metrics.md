# Success metrics

## Success metrics

Measure a two-week baseline with observe mode only, then two weeks with the gate on. Targets below are starting hypotheses to revise after the baseline.

| Metric | Type | Target | How measured |
| --- | --- | --- | --- |
| Minutes per day in red memory pressure | Leading | Down 80% vs. baseline | Daemon samples pressure every interval |
| Swap used during multi-agent runs | Leading | Under 2 GB peak | Daemon swap samples |
| Attributed share of reserved memory | Leading | Over 95% | Reserved GB under worktrees ÷ total reserved |
| Agent recovery after a deny | Leading | Over 70% reuse, stop or wait instead of failing | Audit log + next command from that worktree |
| Tart "too many VMs" failures | Leading | Zero | Audit log + Tart errors |
| Orphaned resources older than 1 hour | Lagging | Zero at any time | Unattributed row age |
| Gate false denies | Lagging | Under 1 per day | Denies where actual peak later fit in headroom |
| Parallel agents sustained without thrash | Lagging | Up from baseline, ideally 4+ | Max concurrent working agents with pressure not red |


## Reading the audit log

The daemon writes one JSON line per check it answers to `~/.config/headroom/audit/YYYY-MM-DD.jsonl`, gzipped after the day (#35; the fields are `Record` in `internal/audit`).

- **A waiting call** (`BUDGET_WAIT=1`) is one record per poll, sharing a `ticket`. The first is when it queued; an `allow` with that ticket is its success. With no later record it gave up or timed out: the log cannot tell which. A call that gets a new ticket (the daemon restarted, or its ticket expired) shows as two calls, the first as "gave up".
- **A manual call** has no `worktree`.
- **A lost reply** (`"reply":"lost"`) ran ungated: count it as neither an allow nor a deny. `released` says whether its lease was ended.
- **Not recorded:** calls that never reach the daemon (daemon unreachable, remote engine, config error, an option the shim does not know). Evidence for these is the `ungated` list in the samples and the daemon's start and stop lines in `daemon.log`.

`headroom audit [--since 14d|TIME]` counts the calls by outcome, with the reason codes of the denies and give-ups, and classes what followed each deny (see [Metrics from the audit log](#metrics-from-the-audit-log)). It reads the files itself, so it needs no running daemon. TIME is a point in time, such as `2026-12-28` or `2026-12-28T13:49`, local unless it names a zone. A call that waits and last asked less than a ticket's lifetime before the end of the period is "still waiting", not "gave up".

To see the calls themselves, one line per call, its polls folded together:

```sh
gzcat -f ~/.config/headroom/audit/*.jsonl* | jq -nRc '
  [inputs | fromjson? | select(.v == 1)] | to_entries
  | group_by(.value.ticket // "call \(.key)") | sort_by(.[0].key) | .[] | map(.value)
  | {first: .[0].t, last: .[-1].t, records: length, worktree: .[0].worktree, command: .[0].command,
     outcome: (.[-1] | if .reply == "lost" then "ungated" elif .decision == "wait" then "gave up" else .decision end),
     reasons: ([.[].reasons[]?.code] | unique)}'
```

`fromjson?` skips a line a crash cut short. A crash while a day is gzipped can leave that day's records twice; `audit.Read` drops the repeats, this recipe does not. When a day has both `D.jsonl` and `D.jsonl.gz`, this recipe reads the plain file first, so a wait in the archive whose allow is only in the plain file shows as "gave up"; `audit.Read` reads the archive first.

### Metrics from the audit log

**Recovery after a deny.** A deny event is a delivered `deny` for a worktree, or a ticket that ended without an allow. It is classed by the 10 minutes after it, in the same worktree:

1. *waited*: the next call of the same command queued and was allowed;
2. *failed*: an ungated container or VM appeared in the worktree (from the samples). This goes before *retried*, because a later allow does not undo a start past the gate;
3. *retried*: a later delivered allow of the same kind, of a call that first asked after the event. A call that was already queued does not count;
4. *failed*: three or more further denies of the same command, and no allow that counts under 3;
5. *quiet*: none of these.

`headroom audit` gives each event one class, the first that applies. An event is timed at its last record. A manual call's deny is counted but not classed: there is no worktree to follow.

*Appeared* means: in a sample inside the 10 minutes, and not in the last sample before the event (at most a minute before it), matched by name, kind and worktree. One listed there without a worktree, with the same name and kind, was already there too: its worktree was only found later.

An event is *fully sampled* when there is a sample in the minute before it, and no gap of more than a minute from there to the end of its 10 minutes. One that is not is still classed, by what its samples show. If they show no ungated start, one could have been missed, and the output says how many such events there are.

A sample in which `docker`, `podman` or `tart` is marked stale is ignored: it is not the last sample before an event, it closes no gap, and what it lists is not read. The last sample before an event is the last fresh one in the minute before it; if there is none, the event has none. An engine that is not installed or not running is not stale: its reading is fresh and empty. Known limit: a start during a stale stretch shorter than a minute, just before the deny, can still count as *failed*.

An event whose 10 minutes have not passed by the end of the period is "too recent", without a class.

The output also counts *waited or retried* together, out of the classed events. The daemon cannot see reuse (`docker exec` never asks), so *quiet* is reported separately and is never part of that count.

**False denies.** Denies with reason `headroom` where pressure was normal at the deny and stayed normal for 10 minutes, with swap growing no more than 0.5 GB (joined to the samples by time).

**Tart "too many VMs".** Allows with `macos` whose `lease` appears in `daemon.log` as "its tart run exited before its VM appeared" while the samples show two macOS VMs. Also count the denies and waits with reason `vm_slots`.
