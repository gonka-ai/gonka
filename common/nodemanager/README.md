# nodemanager

The gRPC contract between a devshard host and dapi's node manager (`nodemanager.proto`, generated into `gen/` with `make -C common generate-proto`), and the client, retry and capacity code around it.

## Routing hints on an acquisition

`Client.Acquire` forwards two optional hints about the ML node to pick: `sessionKey` (`AcquireMLNodeRequest.session_key`), a conversation key, and `prefixHashes` (`AcquireMLNodeRequest.prefix_block_hashes`), the chained block hashes of the prompt prefix, at most 512. dapi in this tree reads neither and picks the node from the model and the excluded nodes alone (`decentralized-api/nodemanager/server.go`, `AcquireMLNode`). How a devshard host builds them is in [devshardd-inference.md](../../devshard/docs/devshardd-inference.md#session-key-and-prefix-hashes).
