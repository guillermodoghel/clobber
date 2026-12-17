package engine

import (
	"fmt"

	"github.com/clobberhq/clobber/internal/wire"
)

// The event wire format, written for the snapshot: idempotency records live in tenant state and
// hold events, so events need the same explicit, field-by-field treatment the journal gives
// commands. Same rules, same reasons: no reflection, varints, zigzag for signed values, strings
// length prefixed, every map written with its keys sorted. The feed and the projector will want
// these codecs too, which is why they are exported.
//
// Rules for changing it: fields are appended, never reordered or removed, and event kinds keep
// their numbers forever. A decoder that meets a kind it does not know refuses to guess.

// EncodeEvent appends the encoding of an event to dst and returns the extended slice.
func EncodeEvent(dst []byte, ev Event) ([]byte, error) {
	e := wire.Encoder{B: dst}
	if err := encodeEvent(&e, ev); err != nil {
		return nil, err
	}
	return e.B, nil
}

// DecodeEvent reads back exactly what EncodeEvent wrote, refusing trailing bytes.
func DecodeEvent(src []byte) (Event, error) {
	d := wire.Decoder{B: src}
	ev := decodeEvent(&d)
	if err := d.Done(); err != nil {
		return ev, fmt.Errorf("engine: decoding event: %w", err)
	}
	return ev, nil
}

// EncodeEvents encodes a command's events back to back: the shape the idempotency window keeps
// them in, and the shape the projection stores for a cold replay. Never nil: a keyed command
// that produced no events encodes to an empty slice, because a nil slice reaches Postgres as
// NULL, and the sandbox's projector spent five minutes refusing to flush on exactly that
// (idem_replays.events NOT NULL, 2026-09-02) before anyone noticed.
func EncodeEvents(events []Event) ([]byte, error) {
	enc := []byte{}
	var err error
	for _, ev := range events {
		if enc, err = EncodeEvent(enc, ev); err != nil {
			return nil, err
		}
	}
	return enc, nil
}

// DecodeEvents reads back exactly n events written by EncodeEvents, refusing trailing bytes.
func DecodeEvents(src []byte, n int) ([]Event, error) {
	d := wire.Decoder{B: src}
	out := make([]Event, 0, n)
	for i := 0; i < n && d.Err == nil; i++ {
		out = append(out, decodeEvent(&d))
	}
	if err := d.Done(); err != nil {
		return nil, fmt.Errorf("engine: decoding %d events: %w", n, err)
	}
	return out, nil
}

// encodeEvent writes one event into an open encoder. The kind tag makes the encoding
// self-describing, so events can sit inline in a larger stream (the snapshot's tenant record)
// and decodeEvent consumes exactly one.
func encodeEvent(e *wire.Encoder, ev Event) error {
	e.Uint(ev.Seq)
	e.Str(string(ev.Tenant))
	e.Str(string(ev.Market))
	e.Str(string(ev.Cause))
	e.Int(ev.At)
	e.Uint(uint64(ev.Kind()))

	switch b := ev.Body.(type) {
	case MarketCreated:
		e.Str(string(b.Market))
		e.Str(b.Symbol)
		e.Uint(uint64(b.MarketKd))
		e.Uint(uint64(b.Status))
		e.Str(string(b.SettlementCurrency))
		e.Int(int64(b.TickSize))
		e.Int(int64(b.LotSize))
		e.Uint(uint64(b.QtyScale))
		e.Int(int64(b.MinPrice))
		e.Int(int64(b.MaxPrice))
		e.Int(int64(b.MakerFeeBps))
		e.Int(int64(b.TakerFeeBps))
		e.Int(b.ClosesAt)
		e.StrMap(b.Metadata)
	case MarketUpdated:
		e.Str(string(b.Market))
		e.Uint(uint64(b.Status))
		e.Int(b.ClosesAt)
		e.Int(int64(b.MakerFeeBps))
		e.Int(int64(b.TakerFeeBps))
		e.StrMap(b.Metadata)
		e.Str(b.HaltReason)
	case MarketResolved:
		e.Str(string(b.Market))
		e.Uint(uint64(b.Outcome.Kind))
		e.Int(int64(b.Outcome.Value))
		e.Str(b.EvidenceURL)
	case MarketSettled:
		e.Str(string(b.Market))
		e.Int(int64(b.PaidOut))
		e.Int(int64(b.Positions))
	case AccountCreated:
		e.Str(string(b.Account))
		e.Str(b.Reference)
	case BalanceChanged:
		e.Str(string(b.Account))
		e.Uint(uint64(b.Asset.Kind))
		e.Str(string(b.Asset.Currency))
		e.Str(string(b.Asset.Market))
		e.Uint(uint64(b.Reason))
		e.Int(int64(b.TotalDelta))
		e.Int(int64(b.HeldDelta))
		e.Int(int64(b.Total))
		e.Int(int64(b.Held))
		e.Str(b.Note)
	case OrderAccepted:
		e.Str(string(b.Order))
		e.Str(string(b.Account))
		e.Str(b.ClientOrderID)
		e.Uint(uint64(b.Side))
		e.Uint(uint64(b.OrderTp))
		e.Int(int64(b.Price))
		e.Int(int64(b.Qty))
		e.Int(int64(b.FilledQty))
		e.Uint(uint64(b.Status))
		e.Uint(uint64(b.TIF))
	case OrderRejected:
		e.Str(string(b.Order))
		e.Str(string(b.Account))
		e.Str(b.ClientOrderID)
		e.Str(b.Reason)
	case OrderCancelled:
		e.Str(string(b.Order))
		e.Str(string(b.Account))
		e.Str(b.ClientOrderID)
		e.Int(int64(b.RemainingQty))
		e.Uint(uint64(b.Reason))
	case OrderExpired:
		e.Str(string(b.Order))
		e.Str(string(b.Account))
		e.Str(b.ClientOrderID)
		e.Int(int64(b.RemainingQty))
	case Fill:
		e.Str(b.Fill)
		e.Str(b.Trade)
		e.Str(string(b.Order))
		e.Str(string(b.Account))
		e.Uint(uint64(b.Side))
		e.Int(int64(b.Price))
		e.Int(int64(b.Qty))
		e.Uint(uint64(b.Liquidity))
		e.Int(int64(b.Fee))
		e.Int(int64(b.RemainingQty))
	case Trade:
		e.Str(b.Trade)
		e.Int(int64(b.Price))
		e.Int(int64(b.Qty))
		e.Uint(uint64(b.TakerSide))
	case BookDelta:
		encodeLevels(e, b.Bids)
		encodeLevels(e, b.Asks)
	case LimitsChanged:
		e.Int(int64(b.Limits.MaxMarkets))
		e.Int(int64(b.Limits.MaxAccounts))
		e.Int(int64(b.Limits.MaxOpenOrders))
		e.Int(int64(b.Limits.MaxOpenOrdersPerMarket))
	case APIKeyCreated:
		e.Str(string(b.Key))
		e.Uint(uint64(b.Role))
		e.Bool(b.Live)
	case APIKeyRevoked:
		e.Str(string(b.Key))
	case CurrencyConfigured:
		e.Str(string(b.Code))
		e.Uint(uint64(b.Scale))
		e.Str(b.Name)
	case WebhookCreated:
		e.Str(string(b.Webhook))
		e.Str(b.URL)
		e.Uint(uint64(len(b.Events)))
		for _, ev := range b.Events {
			e.Str(ev)
		}
		e.Str(b.Description)
	case WebhookDeleted:
		e.Str(string(b.Webhook))
	case TenantMerged:
		e.Str(string(b.Tenant))
	case TenantEvicted:
		e.Str(string(b.Tenant))
	default:
		return fmt.Errorf("engine: cannot encode event kind %v", ev.Kind())
	}
	return nil
}

// decodeEvent reads one event out of an open decoder, consuming exactly what encodeEvent wrote.
// A failure sticks in the decoder, per the wire package's convention.
func decodeEvent(d *wire.Decoder) Event {
	ev := Event{}
	ev.Seq = d.Uint()
	ev.Tenant = TenantID(d.Str())
	ev.Market = MarketID(d.Str())
	ev.Cause = CommandID(d.Str())
	ev.At = d.Int()
	kind := EventKind(d.Uint())
	if d.Err != nil {
		return ev
	}

	switch kind {
	case EvMarketCreated:
		b := MarketCreated{}
		b.Market = MarketID(d.Str())
		b.Symbol = d.Str()
		b.MarketKd = MarketKind(d.Byte())
		b.Status = MarketStatus(d.Byte())
		b.SettlementCurrency = CurrencyCode(d.Str())
		b.TickSize = Price(d.Int())
		b.LotSize = Qty(d.Int())
		b.QtyScale = d.Byte()
		b.MinPrice = Price(d.Int())
		b.MaxPrice = Price(d.Int())
		b.MakerFeeBps = int32(d.Int())
		b.TakerFeeBps = int32(d.Int())
		b.ClosesAt = d.Int()
		b.Metadata = d.StrMap()
		ev.Body = b
	case EvMarketUpdated:
		b := MarketUpdated{}
		b.Market = MarketID(d.Str())
		b.Status = MarketStatus(d.Byte())
		b.ClosesAt = d.Int()
		b.MakerFeeBps = int32(d.Int())
		b.TakerFeeBps = int32(d.Int())
		b.Metadata = d.StrMap()
		b.HaltReason = d.Str()
		ev.Body = b
	case EvMarketResolved:
		b := MarketResolved{}
		b.Market = MarketID(d.Str())
		b.Outcome.Kind = OutcomeKind(d.Byte())
		b.Outcome.Value = Price(d.Int())
		b.EvidenceURL = d.Str()
		ev.Body = b
	case EvMarketSettled:
		b := MarketSettled{}
		b.Market = MarketID(d.Str())
		b.PaidOut = Amount(d.Int())
		b.Positions = int(d.Int())
		ev.Body = b
	case EvAccountCreated:
		b := AccountCreated{}
		b.Account = AccountID(d.Str())
		b.Reference = d.Str()
		ev.Body = b
	case EvBalanceChanged:
		b := BalanceChanged{}
		b.Account = AccountID(d.Str())
		b.Asset.Kind = AssetKind(d.Byte())
		b.Asset.Currency = CurrencyCode(d.Str())
		b.Asset.Market = MarketID(d.Str())
		b.Reason = BalanceChangeReason(d.Byte())
		b.TotalDelta = Amount(d.Int())
		b.HeldDelta = Amount(d.Int())
		b.Total = Amount(d.Int())
		b.Held = Amount(d.Int())
		b.Note = d.Str()
		ev.Body = b
	case EvOrderAccepted:
		b := OrderAccepted{}
		b.Order = OrderID(d.Str())
		b.Account = AccountID(d.Str())
		b.ClientOrderID = d.Str()
		b.Side = Side(d.Byte())
		b.OrderTp = OrderType(d.Byte())
		b.Price = Price(d.Int())
		b.Qty = Qty(d.Int())
		b.FilledQty = Qty(d.Int())
		b.Status = OrderStatus(d.Byte())
		b.TIF = TimeInForce(d.Byte())
		ev.Body = b
	case EvOrderRejected:
		b := OrderRejected{}
		b.Order = OrderID(d.Str())
		b.Account = AccountID(d.Str())
		b.ClientOrderID = d.Str()
		b.Reason = d.Str()
		ev.Body = b
	case EvOrderCancelled:
		b := OrderCancelled{}
		b.Order = OrderID(d.Str())
		b.Account = AccountID(d.Str())
		b.ClientOrderID = d.Str()
		b.RemainingQty = Qty(d.Int())
		b.Reason = CancelReason(d.Byte())
		ev.Body = b
	case EvOrderExpired:
		b := OrderExpired{}
		b.Order = OrderID(d.Str())
		b.Account = AccountID(d.Str())
		b.ClientOrderID = d.Str()
		b.RemainingQty = Qty(d.Int())
		ev.Body = b
	case EvFill:
		b := Fill{}
		b.Fill = d.Str()
		b.Trade = d.Str()
		b.Order = OrderID(d.Str())
		b.Account = AccountID(d.Str())
		b.Side = Side(d.Byte())
		b.Price = Price(d.Int())
		b.Qty = Qty(d.Int())
		b.Liquidity = Liquidity(d.Byte())
		b.Fee = Amount(d.Int())
		b.RemainingQty = Qty(d.Int())
		ev.Body = b
	case EvTrade:
		b := Trade{}
		b.Trade = d.Str()
		b.Price = Price(d.Int())
		b.Qty = Qty(d.Int())
		b.TakerSide = Side(d.Byte())
		ev.Body = b
	case EvBookDelta:
		b := BookDelta{}
		b.Bids = decodeLevels(d)
		b.Asks = decodeLevels(d)
		ev.Body = b
	case EvLimitsChanged:
		b := LimitsChanged{}
		b.Limits.MaxMarkets = int(d.Int())
		b.Limits.MaxAccounts = int(d.Int())
		b.Limits.MaxOpenOrders = int(d.Int())
		b.Limits.MaxOpenOrdersPerMarket = int(d.Int())
		ev.Body = b
	case EvAPIKeyCreated:
		b := APIKeyCreated{}
		b.Key = KeyID(d.Str())
		b.Role = KeyRole(d.Byte())
		b.Live = d.Bool()
		ev.Body = b
	case EvAPIKeyRevoked:
		b := APIKeyRevoked{}
		b.Key = KeyID(d.Str())
		ev.Body = b
	case EvCurrencyConfigured:
		b := CurrencyConfigured{}
		b.Code = CurrencyCode(d.Str())
		b.Scale = d.Byte()
		b.Name = d.Str()
		ev.Body = b
	case EvWebhookCreated:
		b := WebhookCreated{}
		b.Webhook = WebhookID(d.Str())
		b.URL = d.Str()
		if n := d.Count(); n > 0 && d.Err == nil {
			b.Events = make([]string, 0, n)
			for ; n > 0 && d.Err == nil; n-- {
				b.Events = append(b.Events, d.Str())
			}
		}
		b.Description = d.Str()
		ev.Body = b
	case EvWebhookDeleted:
		b := WebhookDeleted{}
		b.Webhook = WebhookID(d.Str())
		ev.Body = b
	case EvTenantMerged:
		b := TenantMerged{}
		b.Tenant = TenantID(d.Str())
		ev.Body = b
	case EvTenantEvicted:
		b := TenantEvicted{}
		b.Tenant = TenantID(d.Str())
		ev.Body = b
	default:
		d.Err = fmt.Errorf("engine: unknown event kind %d, refusing to guess", kind)
	}
	return ev
}

func encodeLevels(e *wire.Encoder, levels []Level) {
	e.Uint(uint64(len(levels)))
	for _, l := range levels {
		e.Int(int64(l.Price))
		e.Int(int64(l.Size))
	}
}

func decodeLevels(d *wire.Decoder) []Level {
	n := d.Count()
	if d.Err != nil || n == 0 {
		return nil
	}
	out := make([]Level, 0, n)
	for ; n > 0 && d.Err == nil; n-- {
		out = append(out, Level{Price: Price(d.Int()), Size: Qty(d.Int())})
	}
	return out
}
