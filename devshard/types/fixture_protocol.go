package types

// fixtureProtocolVersion is empty in a production binary. Test helpers pin it
// (e.g. to v6) so an inference fixture can apply an unstamped start. It lives
// in types, a leaf package, because both the state machine and test support
// packages must agree on the pin; keeping it in state would make any test
// helper that reads it import the package under test.
var fixtureProtocolVersion string

// SetFixtureProtocolVersion sets the version a state machine uses when the
// caller does not pass one. Production leaves it empty and gets
// EffectiveStateRootAndProtocolVersion.
func SetFixtureProtocolVersion(version string) {
	fixtureProtocolVersion = version
}

// FixtureProtocolVersion is the pinned fixture version, empty in production.
// Session stores written under the pin must record the same version, or a
// recovered session replays under a different tag than the live apply and the
// state roots diverge at the first diff.
func FixtureProtocolVersion() string {
	return fixtureProtocolVersion
}
