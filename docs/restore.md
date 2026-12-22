# After a restore

A backup of showback's database holds the resource ledger (`resource_revisions`) with its rows that were still **open** at the time: a resource
that was running has no `ended_at`. If the database is restored into a new cluster and showback is started as it is, those rows are still running,
and the platform bills hours in which nothing ran (see "What it costs" below). One step prevents that. It belongs between the restore of the
database and the start of showback.

## The step

Run it with showback stopped (its Deployment at 0, and the writers that post to it: `cmp-usage-collector` and the other jobs), after
`RESTORE DATABASE showback` and after the prices are back, and before showback is started.

1. Count the open rows per tenant, with `hack/restore/open-rows.sql` of the release you run.
2. Run `hack/restore/close-open-rows.sql` of the same release. It writes again the newest revision of every resource that has no `ended_at`, with
   `ended_at` = that tenant's `feed_state.last_observed_at` (feed `external`: the last complete snapshot its feed delivered), `ended_estimated = 1`
   and `source = 'restore-close'`. A tenant that was never observed is ended at the row's own start. Older revisions are not touched.
3. Run `open-rows.sql` again: it must return no row.

Both files are one statement each, without a semicolon at the end, so that a recipe can send them as one argument: with a ClickHouse login that may
insert into `showback`, for example `ch "$(cat hack/restore/close-open-rows.sql)"`. Take the files from the tag of the release that is being started,
not from a copy. The statement ends in `SETTINGS join_use_nulls = 0` so that its result does not depend on the session's setting (a user or the server may set
`join_use_nulls = 1`). Measured on ClickHouse 26.11: a session with `join_use_nulls = 1` closes a tenant that was never observed with or without the
clause, because `greatest()` ignores the NULL the join then yields; the clause is a guard, not a fix (`TestRestoreOpenRows_JoinUseNulls`, with the control).

It is safe to run twice: the second run finds nothing open and writes nothing. A row it closed is recognisable: `source = 'restore-close'`
(a row the reader ended carries `ledger-reader`, and `ended_estimated` alone is set by both). Starting showback afterwards changes none of these rows
(its start-up migrations leave the ledger alone, measured for an estate of release 0.13.3 and of 0.15.0).

## What it costs, both ways

Measured (`internal/store/restore_open_rows_test.go`, a tenant at 0.37 EUR an hour):

- **Without the step**, a tenant of the same name returns after 30 hours: the reader ends the old rows at its first poll and showback derives every
  hour in between: 116 rows, 10.73 EUR for hours in which nothing ran. After 3 weeks only the last 72 hours are derived (DERIVE_LOOKBACK): 288 rows,
  26.64 EUR, and the rest is skipped without a message, until someone calls `POST /v1/admin/remeter`: then the whole gap, 2012 rows, 186.11 EUR.
  A tenant that never returns keeps its rows open and derives nothing.
- **With the step**, nothing of the outage is billed, neither by the first pass nor by a remeter. It is decided this way on purpose: a customer is not
  billed for hours nobody can show. The prices of that choice, both known:
  1. **Usage between the feed's last complete snapshot and the end of the backup is not billed.** A healthy feed is at most about 70 seconds behind
     (the reader polls every child every 60 seconds, plus up to 10 seconds of jitter): measured 0.0033 EUR for a 4-core resource. A feed that was
     failing at the time is as far behind as its failure lasted (5 minutes: 0.0167 EUR for the same resource).
  2. **A resource that really kept running outside the cluster** (a database at a cloud provider, for example) and is found again by the new cluster
     under a new UID is billed only from the new cluster's first poll. The ledger does not record the provider's own identifier, so the old and the new
     row cannot be matched: the hours in between are a gap, not a double charge (measured 1.50 EUR for a 1-core resource over 30 hours). List such
     resources by hand and bill the gap if the contract says so.

## The last partial hour

The hour that holds the end of the backup (say the backup ended at 10:30) is derived only up to `last_observed_at`. If the tenant's feed reports again
within the lookback (72 hours by default) the loop derives it by itself. After a longer outage that window is outside the lookback and stays
underived: at most one window per resource. To derive it, with showback running and the tenant's feed reporting again, an admin writer calls

```
POST /v1/admin/remeter?from=2026-12-01T10:00:00Z&to=2026-12-01T11:00:00Z
```

(the hour of the end of the backup, whole hours). This also derives anything else of that range, which after the step is only that half hour.

## Where this is tested

`go test ./internal/store -run TestRestoreOpenRows` (CI job `test`, which fails if the test is skipped or does not run): the case without the step
(30 hours, 3 weeks, with a remeter), a tenant that does not return, the statement over three tenants (a feed that stopped two hours before the backup, a
tenant never observed, a resource with two revisions), twice, the figures above, and the `join_use_nulls = 1` session with a control.
