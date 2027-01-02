# types

The protocol vocabulary shared by the gateway and the hosts: session configuration, escrow state, diffs, transactions, signature preimages and the wire limits of peer messages. It is a leaf package, so anything two other packages must agree on can live here.

## Session group

A group is a list of slot assignments. Slot identifiers must be the compact indices `0..len(group)-1`, because bitmaps are indexed by slot and the transport and user code index the group slice by slot identifier. A group is non-empty and holds at most `MaxGroupSize` (128) slots, which is the width of `Bitmap128`. Setting or testing a bit outside that range does nothing.

`Bitmap128` is a value type (two `uint64` words), so a plain copy is a deep copy. A slice or pointer field would break that.

## Session configuration

Both the user and every host derive the session configuration from the same escrow snapshot through one function, so that a configuration mismatch cannot split the state root. A zero escrow field means "use the compiled default", which keeps escrows created without a snapshot on the old behaviour. Fields that the defaults already fill are then normalised once, when the session is created. How the values travel from chain parameters to the session is in [params-dataflow.md](../docs/params-dataflow.md).

- The vote threshold is a percentage of the group size. A factor of zero keeps the legacy `groupSize/2`. It is frozen into the configuration at session creation, and only the state machine may read it for consensus decisions.
- The seal grace, in nonces and in seconds, and the auto-seal interval are described with their defaults in [inference-lifecycle.md](../docs/inference-lifecycle.md#4-seal-triggers--when-an-inference-leaves-live-ram). The compiled seconds and interval must match the chain's defaults. The validation rate fallback (5000 basis points) does not: the chain default is 1000, and the compiled value applies only when the escrow carries no rate.
- The execution timeout (32 minutes) is also how long the chain still settles an inference, so work held longer cannot be paid for and callers bound their own waits by it.
- The refusal proof window (5 minutes) is how long past its refusal deadline a pending inference waits for the executor to answer a verifier's refusal check. After it, verifiers vote from the evidence they hold.
- The timeout clock is either the legacy wall clock of the start and confirm times or the stamped header time. The escrow fixes the choice when the session binds.

`SessionConfigWithPrice` is the older form of `SessionConfigFromEscrow` with only `TokenPrice` set; new callers pass `EscrowSessionFields`.

## Chat-frame schedule

Two numbers frozen from the escrow control how a streamed answer is packed and signed: "Join", how many content tokens share one gzip chunk after the first, and "Sign every", a count of content tokens, not chunks, between signatures. Zero means the default. The defaults, limits and their reasons are in [chat-frame-signature-design.md](../docs/chat-frame-signature-design.md).

## Chat-frame event chain

A signature over a streamed answer covers a hash chain of the finished server-sent events. The seed binds the escrow, the inference and the prompt. Each content hash combines the previous content hash (or the seed) with the hashes of the events finished since the previous signature, so the newest signature still covers the whole answer. A proof opens one event and carries the others as 32-byte hashes.

Only a complete event, through its terminating blank line, gets a hash; the event can be hashed as it streams. Gzip framing is transport only. Seed, event hash and combine use distinct domain tags, and the event encoding is injective because the event is the whole remainder of the preimage. Combining fails closed (returns nothing) when any input is not 32 bytes.

## Signature preimages

A host or user signs the optional domain tag followed by the deterministic protobuf encoding of the message, with signature fields zeroed. Protobuf does not encode the message type, so two messages with the same field numbers and wire types marshal to identical bytes, and a signature over one would verify as the other. Every signed message therefore needs either a domain tag or a field layout that is unique among the untagged signed messages, and changing a tag is a protocol break for that message family. Height-sync messages keep their tags in the `heightsync` package.

A new protobuf message has to be classified as signed or unsigned in the preimage test, which fails until it is. Optional fields added to a signed message must be omitted rather than encoded empty, so that contents signed before the field existed keep their bytes. The wall-clock fields keep their original field numbers, so that stored messages still decode.

## Peer message decode limits

The byte cap on a peer message is not enough: an empty transaction is 2 bytes on the wire and about 80 bytes decoded, so the byte cap alone admits about forty times its size in heap. Transactions and the repeated entries inside them (timeout votes, error-miss votes, heartbeat sync vectors) are therefore counted from the encoding, before anything is decoded, and summed over all diffs or mempool entries of one message. The defaults fit a full challenge page and scale with the number of diffs. A single vote or sync-vector list holds one entry per slot, so one longer than the group limit is refused, including a list split over repeated fields that protobuf would merge.

A diff's transaction blob can also be checked for framing without building the transactions. A known field with the wrong wire type is skipped the way protobuf unmarshalling skips it, and nesting deeper than a transaction needs fails the check. An empty blob is valid. `txEntryFields` names fields by number, not by descriptor, because package variables initialise before the generated file descriptors.

## Diffs and records

A diff is what the user creates and signs: a nonce and a list of transactions, each exactly one type. The user signature covers the hash of the serialised nonce and transactions. The stored record adds metadata computed on apply, including the warm-key bindings first seen at that nonce. The legacy header-time journal on a record is decode-only: storage never writes it and apply ignores it.

`DecodeDiffWire` takes the nonce from `DiffWire.Nonce`, ignoring any nonce inside `Txs`, and copies the signature and root, so the wire value can be dropped afterwards.

`TxHash` is the first 8 bytes of SHA-256 over the marshalled transaction: a deduplication key, not a unique identity.

## Protocol version

Each session carries the protocol tag stamped at creation, which is also written into settlement payloads and matches the chain's approved version name. Release binaries set it at link time (see [upgrade.md](../docs/upgrade.md)); local builds and tests fall back to a compiled default. The two floor rules apply to tags of the exact form `vN` with N at least 7, and other tags keep the older behaviour; the assigned-count rule reads the leading number of the tag, with or without the `v`:

- from v7 a start is rejected while the height-sync floor is empty;
- from v7 a stamped message (observed height above zero) must also carry an observed time;
- per-slot assigned counts are filled only from v7.

A session replayed from a store must use the version it was written under, or the state roots diverge at the first diff. Test fixtures can pin a version for this reason; a production binary never does. A challenger copies the protocol version from the first start it finds in the diffs.

Two functions read the tag from diffs. `StartProtocolVersion` returns the first non-empty `protocol_version` without verifying any signature: it is a hint, which challengers copy onto `ChallengeReceiptRequest`. `GatewayStartVersion` verifies the creator signature on every diff, requires at least one `MsgStartInference`, and fails on a missing or conflicting version.

## Escrow state and snapshots

The state root commits to the height-sync turn fields and to the sealed accumulator, an incremental commitment over sealed inferences. It does not commit to the last completed height-sync height, which replaying the diffs rebuilds, or to the start and confirm stamp times, which are read from the live record or the floor; the root commits to stamp heights and block hashes only. A state snapshot may also carry the height-sync floor, which is derived memory and not hashed. A snapshot without it predates the field, and the floor is rebuilt from the journal.

## Nonce budget

Finalization needs nonces after the last active one: one diff that requests finalization, one round per slot and a drain round. The highest nonce usable in the active phase is the chain's maximum minus that reserve, so that settlement stays under the chain limit. A maximum of zero means unlimited. The cap applies to diffs that carry new completion work (start, timeout, error miss, validation or vote), not to finishes, finalization or mempool housekeeping.
