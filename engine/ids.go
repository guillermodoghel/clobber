package engine

import "strings"

// Identifiers are distinct types on purpose. Passing an AccountID where a MarketID belongs is a
// compile error, not a runtime mystery at 3am.
type (
	// TenantID is one environment. It is the first field of every composite key in the engine:
	// a request authenticated to one tenant must be physically unable to name another tenant's
	// objects.
	TenantID string
	// AccountID identifies an account inside a tenant. User accounts are minted by the gateway
	// with the acc_ prefix the contract advertises; system accounts use the reserved sys:
	// prefix below.
	AccountID string
	// MarketID identifies a market inside a tenant (the mkt_ prefix in the contract). The
	// human facing symbol is a separate, also unique, field on the market.
	MarketID string
	// OrderID identifies an order inside a tenant (the ord_ prefix in the contract).
	OrderID string
	// KeyID identifies an API key inside a tenant (the key_ prefix). The id is public handle
	// only: the secret never reaches the engine, commands carry its hash. See docs/DECISIONS.md,
	// M1 slice 1.
	KeyID string
	// CurrencyCode is a settlement or base currency: "USDC", "POINTS", anything the tenant has
	// configured.
	CurrencyCode string
)

// systemPrefix marks the accounts the engine owns rather than the customer. The gateway rejects
// any user supplied account id carrying it, so a customer account can never collide with, or
// impersonate, a system account.
const systemPrefix = "sys:"

// The system accounts. They exist so that conservation is exact rather than approximate: every
// unit of value has a counterparty inside the ledger at all times, and the sum of a tenant's
// balances in any asset is always zero.
const (
	// SystemExternal is the counterparty of the funding rails. A credit moves value from here
	// into a user account; a debit moves it back. The contract is explicit that Clobber never
	// touches money rails, so this account represents the assertion that the value exists
	// outside, nothing more.
	SystemExternal AccountID = systemPrefix + "external"
	// SystemFees collects the fees a tenant charges its users.
	SystemFees AccountID = systemPrefix + "fees"
)

// EscrowAccount is the collateral account of one market. Fully collateralized contracts mean that
// at any moment it holds exactly 1.00 of settlement currency per outstanding long contract.
func EscrowAccount(m MarketID) AccountID {
	return AccountID(systemPrefix + "escrow:" + string(m))
}

// IsSystem reports whether an account is engine owned. SystemExternal is expected to run negative
// (it mirrors the value a tenant asserts exists outside Clobber), which is exactly why user input
// must never be able to name a system account.
func (a AccountID) IsSystem() bool {
	return strings.HasPrefix(string(a), systemPrefix)
}
