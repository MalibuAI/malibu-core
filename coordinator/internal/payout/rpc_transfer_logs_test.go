package payout

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTransferLogsTo(t *testing.T) {
	const a = "0xAAaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const b = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	topicB := "0x000000000000000000000000" + b[2:]
	var body, result string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":`+result+`}`)
	}))
	defer srv.Close()
	c := NewHTTPRPCClient(srv.URL, "test", func() string { return "" }, time.Second)

	result = `[{"transactionHash":"0xAB","blockNumber":"0x10","topics":["` + TransferEventTopicHex + `","0x0","` + topicB + `"]},
		{"transactionHash":"0xcd","blockNumber":"0x11","removed":true,"topics":[]}]`
	logs, err := c.TransferLogsTo(context.Background(), USDCContractAddressBase, []string{a, b}, 1, 32)
	if err != nil || len(logs) != 1 || logs[0] != (TransferLog{TxHash: "0xab", ToLower: b, BlockNumber: 16}) {
		t.Fatalf("logs = %+v, %v", logs, err)
	}
	var req struct {
		Params []struct {
			Topics []any `json:"topics"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	to, _ := req.Params[0].Topics[2].([]any)
	if req.Params[0].Topics[1] != nil || len(to) != 2 || to[0] != "0x000000000000000000000000"+strings.ToLower(a[2:]) || to[1] != topicB {
		t.Fatalf("topics = %v", req.Params[0].Topics)
	}
	if !strings.Contains(body, `"fromBlock":"0x1"`) || !strings.Contains(body, `"toBlock":"0x20"`) {
		t.Fatalf("range in %s", body)
	}

	// No recipients must never become "any recipient".
	body = ""
	if logs, err := c.TransferLogsTo(context.Background(), USDCContractAddressBase, nil, 1, 2); err != nil || logs != nil || body != "" {
		t.Fatalf("no recipients: %v %v %q", logs, err, body)
	}
	if _, err := c.TransferLogsTo(context.Background(), USDCContractAddressBase, []string{"0x12"}, 1, 2); err == nil {
		t.Fatal("accepted a short address")
	}
	// A log that cannot be placed fails the lookup instead of being skipped.
	for _, bad := range []string{
		`[{"transactionHash":"0xab","blockNumber":"0x10","topics":["0x1"]}]`,
		`[{"transactionHash":"0xab","blockNumber":"","topics":["0x1","0x2","` + topicB + `"]}]`,
	} {
		result = bad
		if _, err := c.TransferLogsTo(context.Background(), USDCContractAddressBase, []string{b}, 1, 32); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
