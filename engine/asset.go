package engine

// AssetKind distinguishes the two things a balance can be denominated in.
type AssetKind uint8

const (
	// AssetKindInvalid is the zero value, so a forgotten field fails loudly instead of
	// silently meaning "currency".
	AssetKindInvalid AssetKind = 0
	// AssetKindCurrency is money: the settlement currency of a market, or the base and quote
	// of a pair market.
	AssetKindCurrency AssetKind = 1
	// AssetKindContract is a position in one market. Positive is long, negative is short.
	AssetKindContract AssetKind = 2
)

// Asset is what a balance is denominated in. It is a comparable struct so it can be part of a map
// key, and it deliberately carries no scale: scale is a property of the currency's configuration
// and only matters at the decimal boundary, never inside the ledger.
//
// Positions live in the ledger as assets rather than in a positions table of their own. That is
// what makes settlement an ordinary double entry transaction instead of a special case, and it is
// what lets one conservation invariant cover money and contracts alike.
type Asset struct {
	Kind     AssetKind
	Currency CurrencyCode // set when Kind is AssetKindCurrency
	Market   MarketID     // set when Kind is AssetKindContract
}

// Cash returns the asset for a currency.
func Cash(c CurrencyCode) Asset {
	return Asset{Kind: AssetKindCurrency, Currency: c}
}

// Contract returns the asset for positions in a market.
func Contract(m MarketID) Asset {
	return Asset{Kind: AssetKindContract, Market: m}
}

// Valid reports whether the asset is well formed. An asset that fails this never reaches the
// ledger.
func (a Asset) Valid() bool {
	switch a.Kind {
	case AssetKindCurrency:
		return a.Currency != "" && a.Market == ""
	case AssetKindContract:
		return a.Market != "" && a.Currency == ""
	default:
		return false
	}
}

// IsCurrency reports whether the asset is money. Money and contracts follow different rules: a
// user's cash balance may never go negative, a user's contract balance may (that is a short).
func (a Asset) IsCurrency() bool { return a.Kind == AssetKindCurrency }

func (a Asset) String() string {
	switch a.Kind {
	case AssetKindCurrency:
		return string(a.Currency)
	case AssetKindContract:
		return "contract:" + string(a.Market)
	default:
		return "invalid_asset"
	}
}
