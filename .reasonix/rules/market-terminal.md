<!-- Mirror of market-terminal.mdc; edit the source, then re-copy it here (go-revamp has no sync script) -->

# Market Terminal clones

`lecrackzor/MGT-GO` has two working copies on this machine, and they have different jobs.

- `C:\Users\dethrad\Desktop\dev\go-revamp` is the working and testing clone, on branch `revamp`. Every code, docs, and data-shape change goes here. Run tests, builds, and the app from here.
- `C:\Users\dethrad\Desktop\dev\GO` is the stable clone, on `main`, tracking `origin/main`. It is a publish target only. Do not edit, test, or debug in it, and do not treat a difference between the two as drift to reconcile.

Publishing is a copy of the finished tree into `GO`, then commit and push from there. The user does that step; do not mirror changes into `GO` unless asked.

Before relying on a Gexbot endpoint fact, read `internal/api/README.md` in the clone. It holds the route, tier, quota, and recovery-route reference and its last-checked date.
