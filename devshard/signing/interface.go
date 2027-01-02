package signing

type Signer interface {
	Sign(message []byte) ([]byte, error)
	Address() string
}

type Verifier interface {
	RecoverAddress(message []byte, signature []byte) (string, error)
}

type PeerSessionKeyDeriver interface {
	DerivePeerSessionKey(host, version string, keyID byte) ([]byte, error)
}
