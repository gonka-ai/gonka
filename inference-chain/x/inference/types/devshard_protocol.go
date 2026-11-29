package types

// DevshardInferenceAccountingVersion identifies settlements whose per-slot
// assigned counts are signed, rather than inferred from the diff nonce.
const DevshardInferenceAccountingVersion = "v7"

func DevshardUsesInferenceAccounting(version string) bool {
	return version == DevshardInferenceAccountingVersion
}
