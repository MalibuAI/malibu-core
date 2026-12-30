package storage

// PassClientTelemetryRow stores one hashed Pass telemetry observation (no raw IP or UA).
type PassClientTelemetryRow struct {
	AccountID      string
	TimestampMs    int64
	SubnetHash     string
	ASN            string
	UAFamily       string
	HasToolLoop    bool
	CacheRatioBps  int
	PromptTokens   int64
	SessionMissing bool
}

// PassAccountTelemetrySignals summarizes bounded telemetry for one account in a window.
type PassAccountTelemetrySignals struct {
	AccountID            string
	RequestCount         int
	DistinctSubnets      int
	DistinctASNs         int
	DistinctUAFamilies   int
	SharedSubnetPeers    int
	SessionMissingCount  int
	AvgCacheRatioBps     int
	ToolLoopCount        int
	MonotonicGrowthRatio float64
}
