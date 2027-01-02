# signing

The keys and signature forms used by the gateway and the hosts. Which keys may act for a slot, and what is signed, is protocol behaviour described in [signature-verification.md](../docs/signature-verification.md); this package provides the primitives.

## Signers and verifiers

A signer signs a message and reports its gonka bech32 address; a verifier recovers the address from a message and a signature. Signatures are secp256k1 over the SHA-256 of the message. Addresses can be derived from compressed (33-byte) or uncompressed (65-byte) public keys. A signer can be built from a Cosmos keyring entry or from a hex private key.

## Who may sign for a slot

Both binaries recover a signature and then ask one shared rule whether that address may act for the slot, so that a height acknowledgement, confirm, finish, vote, repair, settlement and gossip signature are all judged alike. The rule is described in [signature-verification.md](../docs/signature-verification.md#3-the-identity-layer-signingslotactors).

## Compact signatures

The compact form is the 64-byte `R||S` without the recovery id. A compact signature recovers to more than one candidate public key, so a caller that does not know the key keeps every candidate until a second signature or the expected address tells them apart. Verifying a compact signature rejects the high-S form, which signing never produces.

## Peer session keys

The token key for peer RPC sessions is derived from the host private key with a fixed label, the host, the version and a key identifier. Replicas holding the same private key derive the same token key. The label keeps the output from being usable as a signature over any other message. Changing the key identifier is the emergency rotation: tokens issued under the old identifier stop verifying. A signer that cannot derive the key must not issue tokens.

## Cached Cosmos signer

Payload authentication bytes are signed in the Cosmos encoding (SHA-256, then 64-byte `R||S`, base64), which is what the chain's signature validation checks. The private key is decrypted once and kept in memory. With a file keyring, every signature stats the key record and decrypts again only when its modification time, size or inode changed. A failed stat or a failed decrypt keeps the previous key, so a half-written file does not break signing, and that file version is not retried until it changes again. Memory and OS keyring backends have no file to watch and keep the key for the process lifetime.
