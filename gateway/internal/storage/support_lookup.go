package storage

// SupportEmailMatch summarizes one account matched by an operator support email lookup.
// Unverified is true when every matching identity row uses an unverified provider
// (currently instant_email).
type SupportEmailMatch struct {
	AccountID  string   `json:"account_id"`
	Status     string   `json:"status"`
	CreatedAt  string   `json:"created_at"`
	Providers  []string `json:"providers"`
	Unverified bool     `json:"unverified"`
}
