package types

const (
	// LegacyMsgStartInferenceTypeURL is the marker warm keys were identified by
	// before v0.2.15. The message no longer exists, so authz MsgGrant rejects
	// this type URL and no new grant can carry it. Existing grants are left in
	// place; nothing revokes them.
	LegacyMsgStartInferenceTypeURL = "/inference.inference.MsgStartInference"

	// MsgClaimRewards stays registered so hosts can grant and revoke the
	// devshard warm-key marker. Execution always fails. Expired grants do
	// not identify warm keys.
	WarmKeyGrantMarkerTypeURL = "/inference.inference.MsgClaimRewards"
)
