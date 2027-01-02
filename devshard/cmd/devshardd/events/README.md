# devshardd chain events

A CometBFT WebSocket listener that dispatches escrow-created, escrow-settled, new-block and warm-key events to registered handlers and reconnects on failure.

All registrations must happen before `Start`. The subscription rules are in [chain events](../../../docs/devshardd.md#chain-events).
