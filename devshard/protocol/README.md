# protocol tests

Integration tests that drive a user session, hosts and state machines together, mostly over real HTTP on loopback. They check that the compose path and the host apply path agree on the nonces and state roots each test drives, including deterministic auto-seal, and that timeout, gossip, recovery, settlement and equivocation handling hold end to end.

## Test rig

- The package enables the permissive dialer for its whole run, because the dial-time SSRF guard would otherwise refuse the loopback test servers.
- Timeout-evidence tests run on hosts built with and without a signature verifier, and on both timeout clocks.
- The header map the HTTP stack reads records a height the first time the rig's clock sits on it. The refusal window is 60s and the proof window 300s, so a stamp taken at the rig's first instant is already past refusal.
- The session drops the prefix of diffs every host has applied, so a test that needs the whole journal records the composed diffs itself.
- The parent timeout-evidence test stays sequential: sibling tests mutate `TimeoutBuffer`.
