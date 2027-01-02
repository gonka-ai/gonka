# heightsync

Height sync lets the parties of one escrow (the user's sequencer and the hosts) agree on mainnet block height as a logical clock for the session log. This package owns the log-plane rules, the heartbeat turn model, the anchor cadence on the transport envelope, the signatures and wire helpers, and the height-sync metrics.

## Reference height

Every height written into the log (inference legs, `MsgHeartbeat`, `MsgHeightAck`) is a reference height: it answers "what is the honest logical time of this nonce", never "what does this follower see". A producer stamps `max(own_tip, F(m))` or omits the stamp, where `F(m)` is the highest host-signed stamp at earlier nonces. A first-party oracle reading lives only in the `HeightSyncSection` on the envelope.

## Where the rules are

| Topic | Document |
| --- | --- |
| Floor, stamps, anchors, turns, repair, close-ready, tally, metrics | [implementation constraints](../docs/height-sync-implementation.md) |
| Log-plane checks L0 to L7, errors, marks and disputes | [errors and disputes](../docs/height-sync-errors-and-disputes.md) |
| Schedule, values and overlay validation | [parameters](../docs/height-sync-params.md) |
| Protocol and wire rules | [protocol proposal](../docs/proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md) |
| Scenario catalogue | [tests](../docs/height-sync-tests.md) |

Read the implementation constraints before changing this package: most rules there cannot be caught by the compiler.

## Configuration

`HeartbeatConfig` splits into wall-clock scheduling knobs, which a runtime snapshot may overlay, and block-denominated evaluation knobs, which stay compiled so that every host computes the same verdicts. See [heartbeat configuration](../docs/height-sync-implementation.md#heartbeat-configuration) and [parameters](../docs/height-sync-params.md).
