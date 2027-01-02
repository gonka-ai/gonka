# devshardd sessions

`HostManager` owns the per-escrow sessions of one `devshardd` process: it creates them lazily, recovers them from the shared store, serves payloads for them and wires height-sync into them.

Who may create a session, what is cached and for how long, and the ordering rules of recovery and shutdown are in [devshardd-sessions.md](../../../docs/devshardd-sessions.md). Read it before changing this package.
