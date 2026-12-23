package sqlite

import "errors"

type checkpointMode string

const (
	gatewayDatabaseFileName = "gateway.db"
	storageDirectoryMode    = 0o755
	waitForLocks            = "busy_timeout(5000)"
	doNotWaitForLocks       = "busy_timeout(0)"
	connectionPragmas       = "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=" + waitForLocks + "&_pragma=secure_delete(ON)"
	retryPrimaryCodeMask    = 0xFF
	checkpointNotBusy       = 0
	pageBytes               = 4096

	checkpointFull     checkpointMode = "FULL"
	checkpointTruncate checkpointMode = "TRUNCATE"
)

// ErrLegacyDatabase reports a gateway.db this gateway did not create. See ../README.md, "The devshardctl-database guard".
var (
	ErrLegacyDatabase = errors.New("storage dir holds a gateway.db this gateway did not create; point the gateway at an empty storage dir")

	errCheckpointBusy = errors.New("checkpoint could not move the whole log into the main database file")

	pageOfZeros = make([]byte, pageBytes)

	legacyOnlyTables = []string{"gateway_settings", "gateway_devshards", "gateway_suspicious_hosts", "participant_throttle_state"}
)
