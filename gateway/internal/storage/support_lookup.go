package storage

// SupportEmailMatch summarizes one account matched by an operator support email lookup.
type SupportEmailMatch struct {
	AccountID string   `json:"account_id"`
	Status    string   `json:"status"`
	CreatedAt string   `json:"created_at"`
	Providers []string `json:"providers"`
}
