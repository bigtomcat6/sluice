package opendesign

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// BillingResult keeps the three independently-scoped reads separate. A failed
// section never fills another section, and an account summary never becomes a
// workspace identity or wallet.
type BillingResult struct {
	Preflight          *BillingPreflight
	PreflightAt        time.Time
	PreflightErrorCode string

	Wallet          *WalletBalance
	WalletAt        time.Time
	WalletErrorCode string

	Summary          *BillingSummary
	SummaryAt        time.Time
	SummaryErrorCode string
}

// BillingPreflight is the advisory workspace funding and Coding Plan read.
type BillingPreflight struct {
	SchemaVersion int
	WorkspaceID   string
	MemberID      string
	ModelID       *string
	GeneratedAt   *time.Time
	BalanceUSD    string
	Funding       string
	ModelCovered  *bool
	FundingCheck  string
	CodingPlan    *CodingPlan
}

// CodingPlan is the workspace-scoped Design Plan projection.
type CodingPlan struct {
	WorkspaceID string
	GeneratedAt *time.Time
	Eligible    bool
	Tier        *string
	Windows     []PlanWindow
}

// PlanWindow preserves native credit count strings. Nil credits mean the field
// was absent or null; a known zero remains the string "0".
type PlanWindow struct {
	PolicyID         string
	DurationSeconds  int64
	ResetMode        string
	UsedCredits      *string
	LimitCredits     *string
	RemainingCredits *string
	WindowStart      *time.Time
	ResetsAt         *time.Time
}

// WalletBalance is the exact workspace wallet read. BalanceUSD is retained as a
// decimal string and is never converted through float64.
type WalletBalance struct {
	BillingScopeVersion int
	WorkspaceID         string
	MemberID            string
	BalanceUSD          string
	ExpiresAt           *time.Time
	UpdatedAt           *time.Time
}

// BillingSummary is account-scoped metadata only. It intentionally has no
// workspace wallet field.
type BillingSummary struct {
	MembershipTier                string
	SubscriptionStatus            string
	SubscriptionCurrentPeriodEnd  *time.Time
	SubscriptionCancelAtPeriodEnd *bool
	CreditsPerUSD                 *string
	BalanceUSD                    string
	TotalAvailableCredits         *string
	SubscriptionCredits           *string
	RechargeCredits               *string
	AvailableActions              []string
}

type preflightWire struct {
	SchemaVersion     json.RawMessage `json:"schemaVersion"`
	WorkspaceID       string          `json:"workspaceId"`
	WorkspaceMemberID string          `json:"workspaceMemberId"`
	ModelID           *string         `json:"modelId"`
	GeneratedAt       json.RawMessage `json:"generatedAt"`
	BalanceUSD        string          `json:"balanceUsd"`
	Funding           string          `json:"funding"`
	ModelCovered      *bool           `json:"modelCovered"`
	FundingCheck      *string         `json:"fundingCheck"`
	CodingPlan        *codingPlanWire `json:"codingPlan"`
}

type codingPlanWire struct {
	WorkspaceID       string          `json:"workspaceId"`
	WorkspaceMemberID string          `json:"workspaceMemberId"`
	GeneratedAt       json.RawMessage `json:"generatedAt"`
	Eligible          *bool           `json:"eligible"`
	Tier              *string         `json:"tier"`
	Windows           json.RawMessage `json:"windows"`
}

type windowWire struct {
	PolicyID         string          `json:"policyId"`
	DurationSeconds  json.RawMessage `json:"durationSeconds"`
	ResetMode        json.RawMessage `json:"resetMode"`
	UsedCredits      json.RawMessage `json:"usedCredits"`
	LimitCredits     json.RawMessage `json:"limitCredits"`
	RemainingCredits json.RawMessage `json:"remainingCredits"`
	WindowStart      json.RawMessage `json:"windowStart"`
	ResetsAt         json.RawMessage `json:"resetsAt"`
}

type walletWire struct {
	WorkspaceID         string          `json:"workspaceId"`
	WorkspaceMemberID   string          `json:"workspaceMemberId"`
	BalanceUSD          string          `json:"balanceUsd"`
	BillingScopeVersion json.RawMessage `json:"billingScopeVersion"`
	ExpiresAt           json.RawMessage `json:"expiresAt"`
	UpdatedAt           json.RawMessage `json:"updatedAt"`
}

type summaryWire struct {
	WorkspaceID                   json.RawMessage `json:"workspaceId"`
	MembershipTier                *string         `json:"membershipTier"`
	SubscriptionStatus            *string         `json:"subscriptionStatus"`
	SubscriptionCurrentPeriodEnd  json.RawMessage `json:"subscriptionCurrentPeriodEnd"`
	SubscriptionCancelAtPeriodEnd *bool           `json:"subscriptionCancelAtPeriodEnd"`
	CreditsPerUSD                 json.RawMessage `json:"creditsPerUsd"`
	BalanceUSD                    json.RawMessage `json:"balanceUsd"`
	TotalAvailableCredits         json.RawMessage `json:"totalAvailableCredits"`
	SubscriptionCredits           json.RawMessage `json:"subscriptionCredits"`
	RechargeCredits               json.RawMessage `json:"rechargeCredits"`
	AvailableActions              []string        `json:"availableActions"`
}

var windowFields = []fieldSpec{
	{name: "policyId"},
	{name: "durationSeconds"},
	{name: "resetMode"},
	{name: "usedCredits"},
	{name: "limitCredits"},
	{name: "remainingCredits"},
	{name: "windowStart"},
	{name: "resetsAt"},
}

var codingPlanFields = []fieldSpec{
	{name: "workspaceId"},
	{name: "workspaceMemberId"},
	{name: "generatedAt"},
	{name: "eligible"},
	{name: "tier"},
	{name: "windows", kind: fieldArray, fields: windowFields},
}

var preflightFields = []fieldSpec{
	{name: "schemaVersion"},
	{name: "workspaceId"},
	{name: "workspaceMemberId"},
	{name: "modelId"},
	{name: "generatedAt"},
	{name: "balanceUsd"},
	{name: "funding"},
	{name: "modelCovered"},
	{name: "fundingCheck"},
	{name: "codingPlan", kind: fieldObject, fields: codingPlanFields},
}

var walletFields = []fieldSpec{
	{name: "workspaceId"},
	{name: "workspaceMemberId"},
	{name: "balanceUsd"},
	{name: "billingScopeVersion"},
	{name: "expiresAt"},
	{name: "updatedAt"},
}

var summaryFields = []fieldSpec{
	{name: "workspaceId"},
	{name: "membershipTier"},
	{name: "subscriptionStatus"},
	{name: "subscriptionCurrentPeriodEnd"},
	{name: "subscriptionCancelAtPeriodEnd"},
	{name: "creditsPerUsd"},
	{name: "balanceUsd"},
	{name: "totalAvailableCredits"},
	{name: "subscriptionCredits"},
	{name: "rechargeCredits"},
	{name: "availableActions"},
}

// ReadBilling reads the bound workspace preflight and wallet plus the optional
// account summary in parallel under one eight-second deadline. Each section
// owns its success time and fixed error code.
func (c *Client) ReadBilling(ctx context.Context, binding Binding) BillingResult {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	var (
		preflight     *BillingPreflight
		preflightAt   time.Time
		preflightCode string
		wallet        *WalletBalance
		walletAt      time.Time
		walletCode    string
		summary       *BillingSummary
		summaryAt     time.Time
		summaryCode   string
	)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		preflight, preflightAt, preflightCode = c.readPreflight(ctx, binding)
	}()
	go func() {
		defer wg.Done()
		wallet, walletAt, walletCode = c.readWallet(ctx, binding)
	}()
	go func() {
		defer wg.Done()
		summary, summaryAt, summaryCode = c.readSummary(ctx, binding)
	}()
	wg.Wait()
	return BillingResult{
		Preflight:          preflight,
		PreflightAt:        preflightAt,
		PreflightErrorCode: preflightCode,
		Wallet:             wallet,
		WalletAt:           walletAt,
		WalletErrorCode:    walletCode,
		Summary:            summary,
		SummaryAt:          summaryAt,
		SummaryErrorCode:   summaryCode,
	}
}

func (c *Client) readPreflight(ctx context.Context, binding Binding) (*BillingPreflight, time.Time, string) {
	if !validText(binding.ControlKey, 8192) {
		return nil, time.Time{}, CodeAuthRequired
	}
	if !validText(binding.Workspace.WorkspaceID, 512) || !validText(binding.Workspace.MemberID, 512) {
		return nil, time.Time{}, CodeIdentityMismatch
	}
	path := "/api/v1/workspaces/" + url.PathEscape(binding.Workspace.WorkspaceID) + "/billing/preflight"
	req, err := c.newRequest(ctx, http.MethodGet, path, nil, binding.ControlKey)
	if err != nil {
		return nil, time.Time{}, CodeInvalidRequest
	}
	req.Header.Set("x-vela-workspace-id", binding.Workspace.WorkspaceID)
	raw, code := c.do(req, http.StatusOK)
	if code != "" {
		return nil, time.Time{}, code
	}
	preflight, code := parsePreflight(raw, binding.Workspace.WorkspaceID, binding.Workspace.MemberID)
	if code != "" {
		return nil, time.Time{}, code
	}
	return preflight, time.Now().UTC(), ""
}

func (c *Client) readWallet(ctx context.Context, binding Binding) (*WalletBalance, time.Time, string) {
	if !validText(binding.ControlKey, 8192) {
		return nil, time.Time{}, CodeAuthRequired
	}
	if !validText(binding.Workspace.WorkspaceID, 512) || !validText(binding.Workspace.MemberID, 512) {
		return nil, time.Time{}, CodeIdentityMismatch
	}
	path := "/api/v1/workspaces/" + url.PathEscape(binding.Workspace.WorkspaceID) + "/wallet/balance"
	req, err := c.newRequest(ctx, http.MethodGet, path, nil, binding.ControlKey)
	if err != nil {
		return nil, time.Time{}, CodeInvalidRequest
	}
	req.Header.Set("x-vela-workspace-id", binding.Workspace.WorkspaceID)
	raw, code := c.do(req, http.StatusOK)
	if code != "" {
		return nil, time.Time{}, code
	}
	wallet, code := parseWallet(raw, binding.Workspace.WorkspaceID, binding.Workspace.MemberID)
	if code != "" {
		return nil, time.Time{}, code
	}
	return wallet, time.Now().UTC(), ""
}

func (c *Client) readSummary(ctx context.Context, binding Binding) (*BillingSummary, time.Time, string) {
	if !validText(binding.ControlKey, 8192) {
		return nil, time.Time{}, CodeAuthRequired
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/billing/summary", nil, binding.ControlKey)
	if err != nil {
		return nil, time.Time{}, CodeInvalidRequest
	}
	raw, code := c.do(req, http.StatusOK)
	if code != "" {
		return nil, time.Time{}, code
	}
	summary, code := parseSummary(raw)
	if code != "" {
		return nil, time.Time{}, code
	}
	return summary, time.Now().UTC(), ""
}

func parsePreflight(raw []byte, workspaceID, memberID string) (*BillingPreflight, string) {
	if !validateExactFields(raw, preflightFields) {
		return nil, CodeInvalidResponse
	}
	var wire preflightWire
	if json.Unmarshal(raw, &wire) != nil {
		return nil, CodeInvalidResponse
	}
	version, ok := parseJSONInt(wire.SchemaVersion)
	if !ok || version != 1 {
		return nil, CodeInvalidResponse
	}
	if wire.WorkspaceID == "" || wire.WorkspaceID != workspaceID {
		return nil, CodeIdentityMismatch
	}
	if wire.WorkspaceMemberID == "" || wire.WorkspaceMemberID != memberID {
		return nil, CodeIdentityMismatch
	}
	generatedAt, ok := parseOptionalTime(wire.GeneratedAt)
	if !ok || generatedAt == nil {
		return nil, CodeInvalidResponse
	}
	if !validDecimalString(wire.BalanceUSD, true) {
		return nil, CodeInvalidResponse
	}
	if !validFunding(wire.Funding) {
		return nil, CodeInvalidResponse
	}
	if wire.FundingCheck != nil && !validFundingCheck(*wire.FundingCheck) {
		return nil, CodeInvalidResponse
	}
	if wire.CodingPlan == nil {
		return nil, CodeInvalidResponse
	}
	if wire.CodingPlan.WorkspaceID == "" || wire.CodingPlan.WorkspaceID != workspaceID {
		return nil, CodeIdentityMismatch
	}
	if wire.CodingPlan.WorkspaceMemberID != "" && wire.CodingPlan.WorkspaceMemberID != memberID {
		return nil, CodeIdentityMismatch
	}
	planGeneratedAt, ok := parseOptionalTime(wire.CodingPlan.GeneratedAt)
	if !ok || planGeneratedAt == nil {
		return nil, CodeInvalidResponse
	}
	if wire.CodingPlan.Eligible == nil {
		return nil, CodeInvalidResponse
	}
	windowItems, ok := parseWindowArray(wire.CodingPlan.Windows)
	if !ok {
		return nil, CodeInvalidResponse
	}
	windows := make([]PlanWindow, 0, len(windowItems))
	for _, item := range windowItems {
		window, code := parseWindow(item)
		if code != "" {
			return nil, code
		}
		windows = append(windows, window)
	}
	preflight := &BillingPreflight{
		SchemaVersion: 1,
		WorkspaceID:   wire.WorkspaceID,
		MemberID:      wire.WorkspaceMemberID,
		ModelID:       wire.ModelID,
		GeneratedAt:   generatedAt,
		BalanceUSD:    wire.BalanceUSD,
		Funding:       wire.Funding,
		ModelCovered:  wire.ModelCovered,
		CodingPlan: &CodingPlan{
			WorkspaceID: wire.CodingPlan.WorkspaceID,
			GeneratedAt: planGeneratedAt,
			Eligible:    *wire.CodingPlan.Eligible,
			Tier:        wire.CodingPlan.Tier,
			Windows:     windows,
		},
	}
	if wire.FundingCheck != nil {
		preflight.FundingCheck = *wire.FundingCheck
	}
	return preflight, ""
}

func parseWindowArray(raw json.RawMessage) ([]windowWire, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(trimmed, &items) != nil || len(items) > maxWindows {
		return nil, false
	}
	windows := make([]windowWire, 0, len(items))
	for _, item := range items {
		var window windowWire
		if json.Unmarshal(item, &window) != nil {
			return nil, false
		}
		windows = append(windows, window)
	}
	return windows, true
}

func parseWindow(wire windowWire) (PlanWindow, string) {
	if !validText(wire.PolicyID, 128) {
		return PlanWindow{}, CodeInvalidResponse
	}
	duration, ok := parseJSONInt(wire.DurationSeconds)
	if !ok || duration <= 0 {
		return PlanWindow{}, CodeInvalidResponse
	}
	resetMode, ok := requiredString(wire.ResetMode, 128)
	if !ok {
		return PlanWindow{}, CodeInvalidResponse
	}
	used, ok := optionalUintString(wire.UsedCredits)
	if !ok {
		return PlanWindow{}, CodeInvalidResponse
	}
	limit, ok := optionalUintString(wire.LimitCredits)
	if !ok || (limit != nil && !positiveUintString(*limit)) {
		return PlanWindow{}, CodeInvalidResponse
	}
	remaining, ok := optionalUintString(wire.RemainingCredits)
	if !ok {
		return PlanWindow{}, CodeInvalidResponse
	}
	if limit != nil && remaining != nil && uintStringGreater(*remaining, *limit) {
		return PlanWindow{}, CodeInvalidResponse
	}
	windowStart, ok := parseOptionalTime(wire.WindowStart)
	if !ok {
		return PlanWindow{}, CodeInvalidResponse
	}
	resetsAt, ok := parseOptionalTime(wire.ResetsAt)
	if !ok {
		return PlanWindow{}, CodeInvalidResponse
	}
	return PlanWindow{
		PolicyID:         wire.PolicyID,
		DurationSeconds:  duration,
		ResetMode:        resetMode,
		UsedCredits:      used,
		LimitCredits:     limit,
		RemainingCredits: remaining,
		WindowStart:      windowStart,
		ResetsAt:         resetsAt,
	}, ""
}

func parseWallet(raw []byte, workspaceID, memberID string) (*WalletBalance, string) {
	if !validateExactFields(raw, walletFields) {
		return nil, CodeInvalidResponse
	}
	var wire walletWire
	if json.Unmarshal(raw, &wire) != nil {
		return nil, CodeInvalidResponse
	}
	version, ok := parseJSONInt(wire.BillingScopeVersion)
	if !ok || version != 2 {
		return nil, CodeInvalidResponse
	}
	if wire.WorkspaceID == "" || wire.WorkspaceID != workspaceID {
		return nil, CodeIdentityMismatch
	}
	if wire.WorkspaceMemberID == "" || wire.WorkspaceMemberID != memberID {
		return nil, CodeIdentityMismatch
	}
	if !validDecimalString(wire.BalanceUSD, true) {
		return nil, CodeInvalidResponse
	}
	expiresAt, ok := parseOptionalTime(wire.ExpiresAt)
	if !ok {
		return nil, CodeInvalidResponse
	}
	updatedAt, ok := parseOptionalTime(wire.UpdatedAt)
	if !ok {
		return nil, CodeInvalidResponse
	}
	return &WalletBalance{
		BillingScopeVersion: 2,
		WorkspaceID:         wire.WorkspaceID,
		MemberID:            wire.WorkspaceMemberID,
		BalanceUSD:          wire.BalanceUSD,
		ExpiresAt:           expiresAt,
		UpdatedAt:           updatedAt,
	}, ""
}

func parseSummary(raw []byte) (*BillingSummary, string) {
	if !validateExactFields(raw, summaryFields) {
		return nil, CodeInvalidResponse
	}
	var wire summaryWire
	if json.Unmarshal(raw, &wire) != nil {
		return nil, CodeInvalidResponse
	}
	membershipTier, ok := optionalStringRaw(wire.MembershipTier)
	if !ok {
		return nil, CodeInvalidResponse
	}
	subscriptionStatus, ok := optionalStringRaw(wire.SubscriptionStatus)
	if !ok {
		return nil, CodeInvalidResponse
	}
	periodEnd, ok := parseOptionalTime(wire.SubscriptionCurrentPeriodEnd)
	if !ok {
		return nil, CodeInvalidResponse
	}
	creditsPerUSD, ok := optionalPositiveRate(wire.CreditsPerUSD)
	if !ok {
		return nil, CodeInvalidResponse
	}
	balanceUSD, ok := optionalDecimalString(wire.BalanceUSD)
	if !ok {
		return nil, CodeInvalidResponse
	}
	totalCredits, ok := optionalCredit(wire.TotalAvailableCredits)
	if !ok {
		return nil, CodeInvalidResponse
	}
	subscriptionCredits, ok := optionalCredit(wire.SubscriptionCredits)
	if !ok {
		return nil, CodeInvalidResponse
	}
	rechargeCredits, ok := optionalCredit(wire.RechargeCredits)
	if !ok {
		return nil, CodeInvalidResponse
	}
	if len(wire.AvailableActions) > 64 {
		return nil, CodeInvalidResponse
	}
	for _, action := range wire.AvailableActions {
		if !validText(action, 128) {
			return nil, CodeInvalidResponse
		}
	}
	summary := &BillingSummary{
		SubscriptionCurrentPeriodEnd:  periodEnd,
		SubscriptionCancelAtPeriodEnd: wire.SubscriptionCancelAtPeriodEnd,
		CreditsPerUSD:                 creditsPerUSD,
		TotalAvailableCredits:         totalCredits,
		SubscriptionCredits:           subscriptionCredits,
		RechargeCredits:               rechargeCredits,
		AvailableActions:              wire.AvailableActions,
	}
	if membershipTier != nil {
		summary.MembershipTier = *membershipTier
	}
	if subscriptionStatus != nil {
		summary.SubscriptionStatus = *subscriptionStatus
	}
	if balanceUSD != nil {
		summary.BalanceUSD = *balanceUSD
	}
	return summary, ""
}

func optionalStringRaw(value *string) (*string, bool) {
	if value == nil {
		return nil, true
	}
	if !validTextAllowEmpty(*value, 128) {
		return nil, false
	}
	return value, true
}

func validFunding(value string) bool {
	switch value {
	case "coding_plan", "wallet", "gateway":
		return true
	default:
		return false
	}
}

func validFundingCheck(value string) bool {
	switch value {
	case "available", "insufficient", "unknown":
		return true
	default:
		return false
	}
}
