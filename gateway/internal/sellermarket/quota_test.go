package sellermarket

import "testing"

func TestUpstreamQuotaExhausted(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		quota  bool
		record int
	}{
		{"openai quota 429", 429, `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","param":null,"code":"insufficient_quota"}}`, true, 402},
		{"code only", 429, `{"error":{"code":"insufficient_quota"}}`, true, 402},
		{"type only", 429, `{"error":{"type":"insufficient_quota","code":null}}`, true, 402},
		{"rate limit 429", 429, `{"error":{"type":"requests","code":"rate_limit_exceeded"}}`, false, 429},
		{"numeric code", 429, `{"error":{"code":429,"message":"quota"}}`, false, 429},
		{"empty 429", 429, ``, false, 429},
		{"not json", 429, `insufficient_quota`, false, 429},
		{"402", 402, ``, true, 402},
		{"quota text on 500", 500, `{"error":{"code":"insufficient_quota"}}`, false, 500},
		{"quota text on 401", 401, `{"error":{"code":"insufficient_quota"}}`, false, 401},
	}
	for _, c := range cases {
		if got := UpstreamQuotaExhausted(c.status, []byte(c.body)); got != c.quota {
			t.Errorf("%s: UpstreamQuotaExhausted = %v, want %v", c.name, got, c.quota)
		}
		if got := PassiveFailureStatus(c.status, []byte(c.body)); got != c.record {
			t.Errorf("%s: PassiveFailureStatus = %d, want %d", c.name, got, c.record)
		}
	}
	if ClassifyFailure(PassiveFailureStatus(429, []byte(cases[0].body))) != "upstream_quota_exhausted" {
		t.Fatal("quota 429 must classify as upstream_quota_exhausted")
	}
	if ComputeBackoff(PassiveFailureStatus(429, []byte(cases[0].body)), 1) == ComputeBackoff(429, 1) {
		t.Fatal("quota 429 must take the auth/quota backoff, not the rate-limit one")
	}
}
