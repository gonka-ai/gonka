package types

var fixtureProtocolVersion string

func SetFixtureProtocolVersion(version string) {
	fixtureProtocolVersion = version
}

func FixtureProtocolVersion() string {
	return fixtureProtocolVersion
}
