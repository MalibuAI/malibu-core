package prepaid

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/payout"
)

const (
	// trc20TransferTopicNoPrefix is keccak256("Transfer(address,address,uint256)") without 0x.
	trc20TransferTopicNoPrefix = "ddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

	tronRPCMaxBodyBytes = 2 << 20 // 2 MiB cap per FullNode response
	tronRPCTimeout      = 10 * time.Second

	// Providers enforce credit-per-second caps and suspend queries for a few
	// seconds once exceeded. TRC-20 account listing calls cost 200 credits
	// against a 500 credits/s cap (max 2 calls/s), so 600ms spacing keeps at
	// most 2 calls inside any 1s window with jitter margin. A 3-call
	// verification takes 1.2s of pacing plus RTT uncontended (longer if a
	// background tick shares the pace), fitting within tronSubmitTimeout (8s)
	// and leaving headroom for tronSubmitMaxWait (4s) under normal latency.
	tronRPCRequestGap   = 600 * time.Millisecond
	tronRPCDefaultPause = 5 * time.Second
	tronRPCMaxPause     = time.Minute
)

var (
	tronTxIDPattern              = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errTronTransferNotCreditable = errors.New("transaction does not contain a confirmed Tron TRC-20 USDT transfer to your deposit address")
	errTronBelowMinDeposit       = errors.New("USDT deposit is below the minimum deposit amount")
	errTronRPCDisagreement       = errors.New("Tron RPC endpoints disagree about transfer transaction")
	errTronRateLimited           = errors.New("tron rpc rate limited")
	errTronNoTurn                = errors.New("no time left for a spaced tron rpc request")
	tronSuspendedPattern         = regexp.MustCompile(`suspended for (\d{1,4}) ?s`)
)

type tronTransaction struct {
	TxID string `json:"txID"`
	Ret  []struct {
		ContractRet string `json:"contractRet"`
	} `json:"ret"`
}

type tronReceipt struct {
	Result string `json:"result"`
}

type tronEventLog struct {
	Address string   `json:"address"`
	Topics  []string `json:"topics"`
	Data    string   `json:"data"`
}

type tronTransactionInfo struct {
	ID             string         `json:"id"`
	BlockNumber    uint64         `json:"blockNumber"`
	BlockTimeStamp int64          `json:"blockTimeStamp"`
	Receipt        *tronReceipt   `json:"receipt"`
	Log            []tronEventLog `json:"log"`
}

// tronChain is the minimal Tron FullNode HTTP API surface needed for dual-RPC
// TRC-20 deposit verification and optional candidate discovery.
type tronChain interface {
	GetNowBlock(ctx context.Context) (uint64, error)
	GetNowBlockTimestampMs(ctx context.Context) (int64, error)
	GetTransactionByID(ctx context.Context, txid string) (*tronTransaction, error)
	GetTransactionInfoByID(ctx context.Context, txid string) (*tronTransactionInfo, error)
	ListRecentTRC20To(ctx context.Context, tronAddress, usdtContract string, limit int, minAmount int64) (txids []string, fullPage bool, err error)
}

// TronRPCEndpointConfig configures one Tron HTTP API endpoint.
type TronRPCEndpointConfig struct {
	URL          string
	APIKey       string
	APIKeyHeader string
}

type httpTronRPCClient struct {
	baseURL      string
	apiKey       string
	apiKeyHeader string
	client       *http.Client
	pace         tronRequestPace
}

// tronRequestPace spaces the requests to one endpoint and holds them back while
// the endpoint refuses requests.
type tronRequestPace struct {
	mu          sync.Mutex
	gap         time.Duration
	next        time.Time // earliest start of the next request
	pausedUntil time.Time
}

// wait returns when the next request may start. When that is after the deadline
// of ctx it fails at once, without taking a turn: with errTronRateLimited while
// the endpoint is refusing requests, otherwise with errTronNoTurn.
func (p *tronRequestPace) wait(ctx context.Context) error {
	for {
		p.mu.Lock()
		now := time.Now()
		at, late := p.next, errTronNoTurn
		if p.pausedUntil.After(at) {
			at, late = p.pausedUntil, errTronRateLimited
		}
		if !at.After(now) {
			p.next = now.Add(p.gap)
			p.mu.Unlock()
			return ctx.Err()
		}
		p.mu.Unlock()
		if deadline, ok := ctx.Deadline(); ok && at.After(deadline) {
			return late
		}
		// Look again afterwards: another request may have taken the turn, or
		// the endpoint may have started to refuse requests.
		timer := time.NewTimer(at.Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (p *tronRequestPace) pause(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if until := time.Now().Add(d); until.After(p.pausedUntil) {
		p.pausedUntil = until
	}
}

// tronPauseFor reads how long a refusing endpoint asks to be left alone.
func tronPauseFor(header http.Header, body []byte) time.Duration {
	seconds := strings.TrimSpace(header.Get("Retry-After"))
	if m := tronSuspendedPattern.FindSubmatch(body); m != nil {
		seconds = string(m[1])
	}
	n, err := strconv.Atoi(seconds)
	if err != nil || n <= 0 {
		return tronRPCDefaultPause
	}
	return min(time.Duration(min(n, 3600))*time.Second, tronRPCMaxPause)
}

func newHTTPTronRPCClient(ep TronRPCEndpointConfig) *httpTronRPCClient {
	hdr := strings.TrimSpace(ep.APIKeyHeader)
	if hdr == "" && strings.TrimSpace(ep.APIKey) != "" {
		hdr = "TRON-PRO-API-KEY"
	}
	return &httpTronRPCClient{
		baseURL:      strings.TrimRight(strings.TrimSpace(ep.URL), "/"),
		apiKey:       strings.TrimSpace(ep.APIKey),
		apiKeyHeader: hdr,
		client:       &http.Client{Timeout: tronRPCTimeout},
		pace:         tronRequestPace{gap: tronRPCRequestGap},
	}
}

func (c *httpTronRPCClient) doJSON(ctx context.Context, method, path string, reqBody any, out any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, payout.WithoutURL(err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" && c.apiKeyHeader != "" {
		req.Header.Set(c.apiKeyHeader, c.apiKey)
	}
	if err := c.pace.wait(ctx); err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, payout.WithoutURL(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, tronRPCMaxBodyBytes+1))
	if err != nil {
		return resp.StatusCode, err
	}
	if len(raw) > tronRPCMaxBodyBytes {
		return resp.StatusCode, errors.New("tron rpc response exceeds size limit")
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		c.pace.pause(tronPauseFor(resp.Header, raw))
		return resp.StatusCode, fmt.Errorf("%w: HTTP %d", errTronRateLimited, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("tron rpc HTTP %d", resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("tron rpc invalid json: %w", err)
		}
	}
	return resp.StatusCode, nil
}

func (c *httpTronRPCClient) GetNowBlock(ctx context.Context) (uint64, error) {
	var resp struct {
		BlockHeader struct {
			RawData struct {
				Number uint64 `json:"number"`
			} `json:"raw_data"`
		} `json:"block_header"`
	}
	if _, err := c.doJSON(ctx, http.MethodPost, "/wallet/getnowblock", map[string]any{}, &resp); err != nil {
		return 0, err
	}
	if resp.BlockHeader.RawData.Number == 0 {
		return 0, errors.New("tron rpc returned empty block number")
	}
	return resp.BlockHeader.RawData.Number, nil
}

func (c *httpTronRPCClient) GetNowBlockTimestampMs(ctx context.Context) (int64, error) {
	var resp struct {
		BlockHeader struct {
			RawData struct {
				Number    uint64 `json:"number"`
				Timestamp int64  `json:"timestamp"`
			} `json:"raw_data"`
		} `json:"block_header"`
	}
	if _, err := c.doJSON(ctx, http.MethodPost, "/wallet/getnowblock", map[string]any{}, &resp); err != nil {
		return 0, err
	}
	if resp.BlockHeader.RawData.Number == 0 || resp.BlockHeader.RawData.Timestamp <= 0 {
		return 0, errors.New("tron rpc returned empty block header timestamp")
	}
	return resp.BlockHeader.RawData.Timestamp, nil
}

func (c *httpTronRPCClient) GetTransactionByID(ctx context.Context, txid string) (*tronTransaction, error) {
	var resp tronTransaction
	if _, err := c.doJSON(ctx, http.MethodPost, "/wallet/gettransactionbyid", map[string]string{"value": txid}, &resp); err != nil {
		return nil, err
	}
	if resp.TxID == "" {
		return nil, nil
	}
	return &resp, nil
}

func (c *httpTronRPCClient) GetTransactionInfoByID(ctx context.Context, txid string) (*tronTransactionInfo, error) {
	var resp tronTransactionInfo
	if _, err := c.doJSON(ctx, http.MethodPost, "/wallet/gettransactioninfobyid", map[string]string{"value": txid}, &resp); err != nil {
		return nil, err
	}
	if resp.ID == "" {
		return nil, nil
	}
	return &resp, nil
}

// ListRecentTRC20To queries TronGrid's v1 TRC-20 transfer listing for candidate
// txid discovery. Results are NEVER trusted for crediting; every returned txid
// MUST pass full dual-RPC verification across all configured endpoints. The list
// is newest first and includes transfers that are still confirming, so the buyer
// can see them. verifyTronTRC20Tx decides when one is final.
//
// Transactions listed in full that pay less than minAmount are left out, so
// small unwanted transfers cannot crowd out a real deposit.
func (c *httpTronRPCClient) ListRecentTRC20To(ctx context.Context, tronAddress, usdtContract string, limit int, minAmount int64) (txids []string, fullPage bool, err error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	q := url.Values{}
	q.Set("only_to", "true")
	q.Set("contract_address", usdtContract)
	q.Set("order_by", "block_timestamp,desc")
	q.Set("limit", fmt.Sprintf("%d", limit))
	path := fmt.Sprintf("/v1/accounts/%s/transactions/trc20?%s", url.PathEscape(tronAddress), q.Encode())
	var resp struct {
		Success bool `json:"success"`
		Data    []struct {
			TransactionID string `json:"transaction_id"`
			Value         string `json:"value"`
			BlockTime     int64  `json:"block_timestamp"`
		} `json:"data"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, false, err
	}
	if !resp.Success {
		return nil, false, errors.New("tron rpc trc20 list returned success=false")
	}
	rows := resp.Data[:min(len(resp.Data), limit)]
	fullPage = len(rows) == limit
	type listedTx struct {
		total *big.Int
		keep  bool // the total is unknown or may be incomplete
	}
	byID := make(map[string]*listedTx, len(rows))
	ids := make([]string, 0, len(rows))
	for _, item := range rows {
		txid := strings.ToLower(strings.TrimSpace(item.TransactionID))
		if !tronTxIDPattern.MatchString(txid) {
			continue
		}
		tx := byID[txid]
		if tx == nil {
			tx = &listedTx{total: new(big.Int)}
			byID[txid] = tx
			ids = append(ids, txid)
		}
		// Transactions of the last block on a full page may have more
		// transfers on the next page.
		cut := fullPage && item.BlockTime == rows[len(rows)-1].BlockTime
		if v, ok := new(big.Int).SetString(item.Value, 10); ok && v.Sign() >= 0 && !cut {
			tx.total.Add(tx.total, v)
		} else {
			tx.keep = true
		}
	}
	minTotal := big.NewInt(minAmount)
	return slices.DeleteFunc(ids, func(id string) bool {
		tx := byID[id]
		return !tx.keep && tx.total.Cmp(minTotal) < 0
	}), fullPage, nil
}

type tronTransferVerification struct {
	fromTronAddr     string
	amountCredits    int64
	blockNumber      uint64
	blockTimestampMs int64
	confirmations    uint64
	final            bool
	retryable        bool
	err              error
}

// verifyTronTRC20Tx verifies txid across ALL configured Tron RPC endpoints
// (>= 2 distinct hosts must agree) that:
//  1. Both tx.ret[0].contractRet == "SUCCESS" and info.receipt.result == "SUCCESS".
//  2. head_block - tx_block >= minConfirmations on every endpoint.
//  3. Event logs strictly emitted by usdtContractHex20 contain TRC-20 Transfer
//     events whose `to` topic matches targetTronHex (the authenticated account's
//     derived address).
//  4. Total transferred value is >= minDepositCredits and does not overflow int64.
func verifyTronTRC20Tx(
	ctx context.Context,
	rpcs []tronChain,
	txid string,
	usdtContractHex20 string,
	targetTronHex string,
	minConfirmations int,
	minDepositCredits int64,
) tronTransferVerification {
	if len(rpcs) < 2 {
		return tronTransferVerification{retryable: true, err: errors.New("at least two Tron RPC endpoints are required")}
	}
	txid = strings.ToLower(strings.TrimSpace(txid))
	if !tronTxIDPattern.MatchString(txid) {
		return tronTransferVerification{final: true, retryable: false, err: errors.New("invalid Tron txid")}
	}
	usdtHex20 := normalizeTronLogAddress20(usdtContractHex20)
	targetHex20 := normalizeTronLogAddress20(targetTronHex)
	if len(usdtHex20) != 40 || len(targetHex20) != 40 {
		return tronTransferVerification{retryable: true, err: errors.New("invalid Tron contract or target address")}
	}
	if minConfirmations < 1 {
		minConfirmations = 19
	}

	var (
		firstOK          bool
		fromHex20        string
		amountCredits    int64
		blockNumber      uint64
		blockTimestampMs int64
		minConfs         uint64
		unconfirmed      bool
	)

	// Ask every endpoint at the same time; the first failure settles it.
	type answer struct {
		i    int
		head uint64
		tx   *tronTransaction
		info *tronTransactionInfo
		err  error
	}
	lookupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan answer, len(rpcs))
	for i, rpc := range rpcs {
		go func() {
			a := answer{i: i}
			// An unknown transaction costs one call, not three.
			a.tx, a.err = rpc.GetTransactionByID(lookupCtx, txid)
			if a.err == nil && a.tx != nil {
				if a.head, a.err = rpc.GetNowBlock(lookupCtx); a.err == nil {
					a.info, a.err = rpc.GetTransactionInfoByID(lookupCtx, txid)
				}
			}
			answers <- a
		}()
	}
	byRPC := make([]answer, len(rpcs))
	for range rpcs {
		a := <-answers
		if a.err != nil {
			return tronTransferVerification{retryable: true, err: a.err}
		}
		if a.tx == nil || a.info == nil || a.info.BlockNumber == 0 || a.info.BlockTimeStamp <= 0 {
			return tronTransferVerification{final: false, retryable: true}
		}
		byRPC[a.i] = a
	}

	for i, a := range byRPC {
		head, tx, info := a.head, a.tx, a.info
		if !strings.EqualFold(tx.TxID, txid) || !strings.EqualFold(info.ID, txid) {
			return tronTransferVerification{retryable: true, err: errors.New("Tron RPC returned mismatched txid")}
		}
		confs := uint64(0)
		if head >= info.BlockNumber {
			confs = head - info.BlockNumber
		}
		if confs < uint64(minConfirmations) {
			unconfirmed = true
		}
		senderHex20, amt, ok := parseTronTRC20Transfer(tx, info, usdtHex20, targetHex20)
		if i == 0 {
			firstOK, fromHex20, amountCredits, blockNumber, blockTimestampMs, minConfs = ok, senderHex20, amt, info.BlockNumber, info.BlockTimeStamp, confs
			continue
		}
		if confs < minConfs {
			minConfs = confs
		}
		if ok != firstOK || info.BlockNumber != blockNumber || info.BlockTimeStamp != blockTimestampMs || (ok && (senderHex20 != fromHex20 || amt != amountCredits)) {
			return tronTransferVerification{
				blockNumber: blockNumber,
				final:       false,
				retryable:   true,
				err:         errTronRPCDisagreement,
			}
		}
	}

	if unconfirmed {
		// All configured RPCs agreed on this transfer; still display-only until final.
		pending := tronTransferVerification{
			blockNumber:   blockNumber,
			confirmations: minConfs,
			final:         false,
			retryable:     true,
		}
		if firstOK {
			pending.amountCredits = amountCredits
		}
		return pending
	}

	if !firstOK {
		return tronTransferVerification{
			blockNumber:   blockNumber,
			confirmations: minConfs,
			final:         true,
			retryable:     false,
			err:           errTronTransferNotCreditable,
		}
	}
	if minDepositCredits > 0 && amountCredits < minDepositCredits {
		return tronTransferVerification{
			blockNumber:   blockNumber,
			amountCredits: amountCredits,
			confirmations: minConfs,
			final:         true,
			retryable:     false,
			err:           errTronBelowMinDeposit,
		}
	}
	fromBase58, err := TronHex20ToBase58(fromHex20)
	if err != nil {
		return tronTransferVerification{
			blockNumber:   blockNumber,
			confirmations: minConfs,
			final:         true,
			retryable:     false,
			err:           errTronTransferNotCreditable,
		}
	}
	return tronTransferVerification{
		fromTronAddr:     fromBase58,
		amountCredits:    amountCredits,
		blockNumber:      blockNumber,
		blockTimestampMs: blockTimestampMs,
		confirmations:    minConfs,
		final:            true,
		retryable:        false,
	}
}

func parseTronTRC20Transfer(tx *tronTransaction, info *tronTransactionInfo, usdtHex20, targetHex20 string) (fromHex20 string, totalCredits int64, ok bool) {
	if tx == nil || info == nil {
		return "", 0, false
	}
	// Require BOTH outer transaction contractRet == "SUCCESS" AND smart contract receipt.result == "SUCCESS".
	if len(tx.Ret) == 0 || tx.Ret[0].ContractRet != "SUCCESS" {
		return "", 0, false
	}
	if info.Receipt == nil || info.Receipt.Result != "SUCCESS" {
		return "", 0, false
	}
	for _, lg := range info.Log {
		if normalizeTronLogAddress20(lg.Address) != usdtHex20 {
			continue
		}
		if len(lg.Topics) != 3 {
			continue
		}
		t0 := normalizeHexTopic64(lg.Topics[0])
		t1 := normalizeHexTopic64(lg.Topics[1])
		t2 := normalizeHexTopic64(lg.Topics[2])
		if t0 != trc20TransferTopicNoPrefix || t1 == "" || t2 == "" {
			continue
		}
		from, okFrom := topicToHex20(t1)
		to, okTo := topicToHex20(t2)
		if !okFrom || !okTo || to != targetHex20 {
			continue
		}
		val, okVal := parseUint256Int64(lg.Data)
		if !okVal || val <= 0 {
			return "", 0, false
		}
		if math.MaxInt64-totalCredits < val {
			return "", 0, false
		}
		totalCredits += val
		if fromHex20 == "" {
			fromHex20 = from
		}
	}
	if totalCredits <= 0 || fromHex20 == "" {
		return "", 0, false
	}
	return fromHex20, totalCredits, true
}

func normalizeTronLogAddress20(raw string) string {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "0x"))
	if len(s) == 42 && strings.HasPrefix(s, "41") {
		s = s[2:]
	}
	if len(s) != 40 {
		return ""
	}
	if _, err := hex.DecodeString(s); err != nil {
		return ""
	}
	return s
}

func normalizeHexTopic64(raw string) string {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "0x"))
	if len(s) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(s); err != nil {
		return ""
	}
	return s
}

func topicToHex20(topic64 string) (string, bool) {
	if len(topic64) != 64 {
		return "", false
	}
	for i := 0; i < 24; i++ {
		if topic64[i] != '0' {
			return "", false
		}
	}
	return topic64[24:], true
}

func parseUint256Int64(rawHex string) (int64, bool) {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(rawHex), "0x"))
	if s == "" || len(s) > 64 {
		return 0, false
	}
	if len(s)%2 == 1 {
		s = "0" + s
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return 0, false
	}
	v := new(big.Int).SetBytes(b)
	if !v.IsInt64() {
		return 0, false
	}
	return v.Int64(), true
}
