package runstore

// Stable operation names keep rendered errors and lint output consistent.
const (
	opStore          = "runstore"
	opOpen           = "runstore open"
	opClose          = "runstore close"
	opValidateRoot   = "runstore validate-root"
	opWriteRecord    = "runstore write-record"
	opCreateRun      = "runstore create-run"
	opReadRecord     = "runstore read-record"
	opAppendEvent    = "runstore append-event"
	opReadEvents     = "runstore read-events"
	opLock           = "runstore lock"
	opUnlock         = "runstore unlock"
	opAtomicWrite    = "runstore atomic-write"
	opMutate         = "runstore mutate"
	opRepairLedger   = "runstore repair-ledger"
	opAcquireLease   = "runstore acquire-lease"
	opHeartbeat      = "runstore heartbeat"
	opReleaseLease   = "runstore release-lease"
	opAddResource    = "runstore add-resource"
	opRemoveResource = "runstore remove-resource"
	opReadResources  = "runstore read-resources"
	opWriteResources = "runstore write-resources"
	opListRuns       = "runstore list-runs"
)
