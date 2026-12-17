package feed

import "github.com/clobberhq/clobber/gateway"

// cellReads is what the feed asks the engine outside the subscribe path: the four typed reads
// its credential check, its ticker sweep and its renderer make. Every one is a gateway method
// (three the sibling handler groups already had, TopOfBook added for the feed); *gateway.Cell
// answers them on the engine side and *gateway.Gateway carries them over the boundary, which is
// what the feed holds. The subscribe path (Gateway.SubscribeAnchored and the FeedAnchor read it
// rides) is not here on purpose: it is the resync mechanism the split reuses whole,
// docs/gateway-engine-split.md, "Subscribe".
type cellReads interface {
	AccountExists(gateway.AccountExistsReq) (gateway.AccountExistsResp, error)
	MarketScales(gateway.MarketScalesReq) (gateway.MarketScalesResp, error)
	CurrencyScale(gateway.CurrencyScaleReq) (gateway.CurrencyScaleResp, error)
	TopOfBook(gateway.TopOfBookReq) (gateway.TopOfBookResp, error)
}

var _ cellReads = (*gateway.Cell)(nil)

func (s *Server) reads() cellReads { return s.cell }
