package boundary

// The query kind registry: one number per typed read, assigned here and kept forever, so that
// the seven handler groups that own the reads (gateway/*_wire.go) could never pick colliding
// numbers in seven files. The names are the gateway's method names; the boundary knows the
// numbers and nothing else about them, which is what lets an old gateway and a new engine agree
// on a kind without sharing a build.
//
// 1 is the boundary's own ping. 2 to 15 are reserved for records the boundary itself may need
// (a subscribe from a seq, an applied-seq probe). A retired kind keeps its number and is never
// reused; a new read takes the next free one.
const (
	QueryListMarkets     QueryKind = 16
	QueryMarketDetail    QueryKind = 17
	QueryBookSnapshot    QueryKind = 18
	QueryListOrders      QueryKind = 19
	QueryMarketScales    QueryKind = 20
	QueryReadOrder       QueryKind = 21
	QueryOrderByClientID QueryKind = 22
	QueryMarketByID      QueryKind = 23
	QueryIdemLookup      QueryKind = 24
	QueryCurrencyScale   QueryKind = 25
	QueryLookupMarket    QueryKind = 26
	QueryCashBalance     QueryKind = 27
	QueryBalances        QueryKind = 28
	QueryListCurrencies  QueryKind = 29
	QueryListTenants     QueryKind = 30
	QueryOpenMarkets     QueryKind = 31
	QueryMarketStatus    QueryKind = 32
	QuerySnapshotTenant  QueryKind = 33
	QueryTenantHash      QueryKind = 34
	QueryTenantGauge     QueryKind = 35
	QueryAccountExists   QueryKind = 36
	QueryPositions       QueryKind = 37
	QueryListAccounts    QueryKind = 38
	QueryLedgerScales    QueryKind = 39
	QueryListWebhooks    QueryKind = 40
	QueryWebhookByID     QueryKind = 41
	QueryTopOfBook       QueryKind = 42

	// The reads the process split itself needs (gateway/split_wire.go): what a gateway asks
	// its engine at connect and on the paths that used to read state directly.
	QueryEngineStatus QueryKind = 43
	QueryKeyView      QueryKind = 44
	QueryFeedAnchor   QueryKind = 45
	QueryDueTenants   QueryKind = 46
	QueryEngineNanos  QueryKind = 47

	// The warm handover (CLO-142, gateway/handover_wire.go): the gateway promotes the slot it
	// is about to feed, at the head of its connect ritual, and a warm slot stops following the
	// journal on it.
	QueryPromote QueryKind = 48

	// The demote that makes a handover reversible (CLO-163, gateway/handover_wire.go): sent to
	// the old slot right before switchTo retires its connection, the inverse of Promote.
	QueryDemote QueryKind = 49

	// The pre-handover differential check (CLO-164, gateway/handover_wire.go): the gateway
	// reads both slots' rings of recent answers for the same seqs before it moves the stream,
	// so a new engine that disagrees with the active one on a real command is refused rather
	// than promoted.
	QueryRecentResults QueryKind = 50
)
