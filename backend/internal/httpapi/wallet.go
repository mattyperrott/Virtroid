package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"virtroid/backend/internal/config"
	"virtroid/backend/internal/store"
	"virtroid/backend/internal/tron"
)

// paymentsRequestID is the signer the payments service uses.
const paymentsRequestID = "virtroid-payments"

// maxWatchedDeposits caps one watch list.
const maxWatchedDeposits = 5000

var tronTxID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (a *API) depositKey() (*tron.DepositKey, bool) {
	if strings.TrimSpace(a.cfg.TronDepositXPub) == "" {
		return nil, false
	}
	key, err := tron.ParseDepositXPub(a.cfg.TronDepositXPub)
	if err != nil {
		return nil, false
	}
	return key, true
}

// getMyWallet shows the account's USDT balance, its deposit address and
// recent history.
func (a *API) getMyWallet(w http.ResponseWriter, r *http.Request) {
	accountID, _, ok := a.requireSignedDeviceRequest(w, r)
	if !ok {
		return
	}
	deposits, ok := a.depositKey()
	if !ok {
		writeAPIError(w, http.StatusNotFound, "wallet_unavailable", "deposits are not enabled yet")
		return
	}
	wallet, err := a.store.AccountWallet(r.Context(), accountID)
	if errors.Is(err, store.ErrAccountNotFound) {
		writeAPIError(w, http.StatusNotFound, "account_not_found", "account not found")
		return
	}
	if err != nil {
		writeInternalAPIError(w, "wallet_lookup_failed", err)
		return
	}
	address, err := deposits.Address(uint32(wallet.DepositIndex))
	if err != nil {
		writeInternalAPIError(w, "deposit_address_failed", err)
		return
	}
	// An account on its own runtime VMs pays for the VM's time, which lasts
	// until the VM is retired after its last use; elsewhere, runtime time.
	policy := a.provisioningPolicy()
	region, err := a.store.AccountProvisionedRegion(r.Context(), accountID, policy)
	if err != nil && !errors.Is(err, store.ErrAccountNotFound) {
		writeInternalAPIError(w, "wallet_lookup_failed", err)
		return
	}
	var vmRetireAfterSeconds int64
	if region != "" {
		vmRetireAfterSeconds = int64(policy.RetireAfter.Seconds())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"currency":                "USDT",
		"network":                 "TRON",
		"token_contract":          tron.USDTContract,
		"balance_micro":           wallet.BalanceMicro,
		"deposit_address":         address,
		"deposits":                nonNilSlice(wallet.Deposits),
		"entries":                 nonNilSlice(wallet.Entries),
		"plan":                    wallet.Plan,
		"trial_seconds_remaining": wallet.TrialSecondsLeft,
		// Deposits end a trial once they add up to the minimum.
		"deposited_micro":            wallet.DepositedMicro,
		"paid_deposit_minimum_micro": wallet.PaidDepositMinimumMicro,
		// What use costs once the account has paid. With runtime_vm_billed
		// the runtime price is per hour of the account's own VM, which is
		// retired runtime_vm_retire_after_seconds after its last use.
		"runtime_price_per_hour_micro":      a.cfg.RuntimePriceHourMicro,
		"storage_price_per_gib_month_micro": a.cfg.StoragePriceGiBMonthMicro,
		"runtime_vm_billed":                 region != "",
		"runtime_vm_retire_after_seconds":   vmRetireAfterSeconds,
	})
}

func nonNilSlice[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func (a *API) requirePaymentsRequest(w http.ResponseWriter, r *http.Request) (*tron.DepositKey, bool) {
	deposits, ok := a.depositKey()
	if !ok || strings.TrimSpace(a.cfg.PaymentsPublicKey) == "" {
		writeAPIError(w, http.StatusNotFound, "payments_disabled", "deposits are not enabled")
		return nil, false
	}
	if !a.requireServiceRequest(w, r, paymentsRequestID, a.cfg.PaymentsPublicKey) {
		return nil, false
	}
	a.touchServiceHeartbeat(r, "payments")
	return deposits, true
}

// paymentsWatchList gives the payments service the deposit addresses to
// watch, those whose wallet was opened most recently first.
func (a *API) paymentsWatchList(w http.ResponseWriter, r *http.Request) {
	deposits, ok := a.requirePaymentsRequest(w, r)
	if !ok {
		return
	}
	watched, err := a.store.DepositWatchList(r.Context(), maxWatchedDeposits)
	if err != nil {
		writeInternalAPIError(w, "deposit_watch_list_failed", err)
		return
	}
	type entry struct {
		Index    int64      `json:"index"`
		Address  string     `json:"address"`
		ViewedAt *time.Time `json:"viewed_at,omitempty"`
	}
	addresses := make([]entry, 0, len(watched))
	for _, watch := range watched {
		address, err := deposits.Address(uint32(watch.Index))
		if err != nil {
			writeInternalAPIError(w, "deposit_address_failed", err)
			return
		}
		addresses = append(addresses, entry{Index: watch.Index, Address: address, ViewedAt: watch.ViewedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"addresses": addresses})
}

// paymentsTreasury tells the payments service's treasury what it cannot read
// itself: the indexd wallet's balance (the indexer's API is not exposed to
// it). The treasury swaps only to addresses set in its own configuration.
func (a *API) paymentsTreasury(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requirePaymentsRequest(w, r); !ok {
		return
	}
	response := map[string]any{}
	if a.sia != nil {
		wallet, err := a.sia.Wallet(r.Context())
		if err != nil {
			log.Printf("payments treasury: indexd wallet: %v", err)
		} else {
			response["sia"] = map[string]string{"address": wallet.Address, "confirmed_hastings": wallet.Confirmed}
		}
	}
	writeJSON(w, http.StatusOK, response)
}

// paymentsDeposit credits a confirmed USDT transfer the payments service
// found. The address must be the one this control plane derives for the
// index, so the payments service cannot credit an address it made up.
func (a *API) paymentsDeposit(w http.ResponseWriter, r *http.Request) {
	deposits, ok := a.requirePaymentsRequest(w, r)
	if !ok {
		return
	}
	var request struct {
		TxID        string    `json:"tx_id"`
		Address     string    `json:"address"`
		Index       int64     `json:"index"`
		AmountMicro int64     `json:"amount_micro"`
		BlockTime   time.Time `json:"block_time"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_deposit", "invalid deposit report")
		return
	}
	request.TxID = strings.ToLower(strings.TrimSpace(request.TxID))
	if !tronTxID.MatchString(request.TxID) || request.AmountMicro <= 0 || request.BlockTime.IsZero() ||
		request.Index < 1 || request.Index > 1<<31-1 {
		writeAPIError(w, http.StatusBadRequest, "invalid_deposit", "invalid deposit report")
		return
	}
	expected, err := deposits.Address(uint32(request.Index))
	if err != nil || expected != strings.TrimSpace(request.Address) {
		writeAPIError(w, http.StatusBadRequest, "deposit_address_mismatch", "the address is not this index's deposit address")
		return
	}
	// The payments key alone can report any amount, so a deposit past the
	// limit waits for the operator, who is told, instead of being credited.
	limit := a.cfg.PaymentsMaxDepositMicro
	if limit <= 0 {
		limit = config.DefaultPaymentsMaxDepositUSDT * 1_000_000
	}
	if request.AmountMicro > limit {
		a.enqueueOperatorNotice(r.Context(), "deposit-held:"+request.TxID,
			fmt.Sprintf("Deposit NOT credited: %s USDT to index %d (tx %s) is over the %s USDT limit. Check it on the chain and credit it by hand.",
				formatMicroUSDT(request.AmountMicro), request.Index, shortTxID(request.TxID), formatMicroUSDT(limit)),
			time.Now())
		writeAPIError(w, http.StatusUnprocessableEntity, "deposit_over_limit", "the deposit is over the limit and waits for the operator")
		return
	}
	credited, err := a.store.CreditDeposit(r.Context(), store.DepositCredit{
		TxID:        request.TxID,
		Address:     expected,
		Index:       request.Index,
		AmountMicro: request.AmountMicro,
		BlockTime:   request.BlockTime,
	})
	if errors.Is(err, store.ErrDepositAccountNotFound) {
		writeAPIError(w, http.StatusNotFound, "deposit_account_not_found", err.Error())
		return
	}
	if err != nil {
		writeInternalAPIError(w, "deposit_credit_failed", err)
		return
	}
	if credited {
		// Every credit is told, so one the chain doesn't show stands out.
		a.enqueueOperatorNotice(r.Context(), "deposit-credited:"+request.TxID,
			fmt.Sprintf("Deposit credited: %s USDT to index %d (tx %s).",
				formatMicroUSDT(request.AmountMicro), request.Index, shortTxID(request.TxID)),
			time.Now())
	}
	writeJSON(w, http.StatusOK, map[string]any{"credited": credited})
}

// paymentsAlert tells the operator what the payments service can't settle by
// itself, such as a deposit the second node contradicts or a sweep it won't
// pay for. The same key is one notice.
func (a *API) paymentsAlert(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requirePaymentsRequest(w, r); !ok {
		return
	}
	var request struct {
		Key  string `json:"key"`
		Text string `json:"text"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_alert", "invalid alert")
		return
	}
	key, text := strings.TrimSpace(request.Key), strings.TrimSpace(request.Text)
	if key == "" || len(key) > 200 || text == "" || len(text) > 600 || !utf8.ValidString(text) {
		writeAPIError(w, http.StatusBadRequest, "invalid_alert", "invalid alert")
		return
	}
	a.enqueueOperatorNotice(r.Context(), "payments-alert:"+key, "Payments: "+text, time.Now())
	writeJSON(w, http.StatusOK, map[string]any{"sent": true})
}

// formatMicroUSDT writes micro-USDT as USDT, without trailing zeros.
func formatMicroUSDT(micro int64) string {
	sign := ""
	if micro < 0 {
		sign, micro = "-", -micro
	}
	whole, frac := micro/1_000_000, micro%1_000_000
	if frac == 0 {
		return fmt.Sprintf("%s%d", sign, whole)
	}
	return strings.TrimRight(fmt.Sprintf("%s%d.%06d", sign, whole, frac), "0")
}

func shortTxID(txID string) string {
	if len(txID) <= 12 {
		return txID
	}
	return txID[:8] + "…" + txID[len(txID)-4:]
}
