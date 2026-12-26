# Way back from 0.15.x, 0.16.0 and 0.17.0 to 0.13.3

0.15.x, 0.16.0 and 0.17.0 drop the price dictionary `price_dict` at their first start (migration 024), and 0.13.3 does not start without it
(`Dictionary (showback.price_dict) not found`). No table, column or row is changed, so the way back is: recreate the dictionary,
and run 0.13.3. Nothing is lost. Going back makes 0.13.3 rewrite the last 72 hours with its own (older) amounts; rolling forward
again corrects them.

## Order (measured on a kind cluster with the real chart, 0.13.3 and 0.15.1; the roll back from 0.16.0 and the statement as `showback_app` were measured on ClickHouse 26.11 with the same result)

0.17.0 itself has not been rolled back in a measurement: its schema files and migrations are those of 0.16.0 (no difference between
the two tags in `ddl/` or in the store's migration code), so the order and the statement are the same. Below, "0.15.x or later"
includes 0.16.0 and 0.17.0.

1. **Roll back first.** Move showback to 0.13.3 by the way your platform installs it (for the Krateo platform: the installer
   release with the previous complete values file). 0.13.3 then fails at start and restarts; the 0.15.x pod keeps serving while
   it does (the 0.13.3 chart rolls, it does not recreate). Nothing is half-applied by the failed start: the views and their
   definitions are unchanged during the restarts.
2. **Run the Job** in `way-back-job.yaml`: fill every `__PLACEHOLDER__` (the check in the file's header, `grep -qE '__[A-Z]' rendered.yaml && echo UNFILLED`, prints nothing when all are filled), create the ConfigMap from `way-back.sh` and
   `price_dict.sql` as the file's header says, apply, and wait for it. Exit 0 and an empty log is success.
3. **Delete the restarting 0.13.3 pod, and only that one.** Find it by its IMAGE and delete it by NAME; never delete by label or "all pods of
   showback". During the roll back the 0.15.x or later pod that was serving is still there, and a restart of it drops the dictionary again
   (and puts the rating view back on `price_periods`), which undoes step 2. Example:

       kubectl -n <namespace> get pods -l app.kubernetes.io/name=showback \
         -o jsonpath='{range .items[*]}{.metadata.name} {.spec.containers[0].image}{"\n"}{end}' | awk '$2 ~ /showback:0\.13\.3$/ {print $1}'
       kubectl -n <namespace> delete pod <that name>

   The pod starts now instead of after its back-off, swaps the view to the dictionary itself and becomes ready.
4. **Check, before you call it done.** Wait until no newer pod is left (`kubectl -n <namespace> get pods` shows only the 0.13.3 pod), then
   `EXISTS DICTIONARY showback.price_dict` must answer 1 and the stored query of `showback.mv_usage_to_showback` must name `price_dict`.
   If it answers 0, run the Job again (step 2) and repeat step 3 for the 0.13.3 pod only.

Do NOT run the statement first and roll back afterwards: every start of 0.15.x, 0.16.0 or 0.17.0 drops the dictionary again
(`dropPriceDictionary` runs on every start), so a restart of the newer pod between the two steps undoes the statement. That was measured:
after the statement, a deleted 0.15.x pod came back in about 3 s and the dictionary was gone. A shorter window remains in the order
above, from the statement until 0.13.3 has swapped the view (about 12 s in the measurement); step 3 keeps it short, and step 4 checks the result.

After going back or forward, the daily figures (`showback_daily`, `showback_daily_by_tag`) are complete only after their next
refresh: both are refreshable views (`REFRESH EVERY 5 MINUTE`), so allow up to 5 minutes before reading them.

## What the statement does and stores

`price_dict.sql` is 0.13.3's own `ddl/004_price_dict.sql` with the database and the user filled in, followed by
`SYSTEM RELOAD DICTIONARY`, so a dictionary that cannot read `price_periods` fails here (`Code: 516`, Job failed) and not at
0.13.3's first rating. Without the reload such a dictionary is created silently and fails only on first use (measured).

The dictionary reads `price_periods` through its own connection, so its definition holds showback_app's password: ClickHouse
stores it in its metadata files and in every `BACKUP` taken while the dictionary exists; `SHOW CREATE DICTIONARY` hides it.
Rolling forward to 0.15.x or later drops the dictionary again. `way-back.sh` reads the password from `CLICKHOUSE_PASSWORD` (the Secret,
via `secretKeyRef`), passes the statement on stdin, and prints only `Code:` / `Received exception` lines: on a failure the client
would otherwise echo the whole statement, password included.

The user needs, on `showback.*`: `CREATE DICTIONARY`, `dictGet`, `SELECT` (on `price_periods`), and `SYSTEM RELOAD DICTIONARY`
(the grant in `hack/clickhouse/grants.sql` has all four).
