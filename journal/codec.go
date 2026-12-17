package journal

import (
	"errors"
	"fmt"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The journal's wire format. It is explicit, field by field, with no reflection anywhere.
//
// Three reasons it is worth the typing. It is the one format we can never change carelessly, since
// old segments have to stay readable forever. It is on the hot path, one encode per command. And
// determinism has to be visible rather than trusted to a library: the only map that reaches this
// file, market metadata, is written with its keys sorted, right here where you can see it.
//
// Rules for changing it: fields are appended, never reordered or removed, and command kinds keep
// their numbers forever. A decoder that meets a kind it does not know refuses to guess.

const (
	// formatVersion rides on every segment header. Bump it only for a change old readers cannot
	// survive.
	//
	// Version 2 added the engine behaviour version to the header. It is a different question from
	// this one: this says how the bytes are laid out, that says what the engine does with them.
	// See engine.BehaviourVersion.
	// Version 3 appended the idempotency key and request hash to the command header. Format 2
	// segments stay readable forever: the decoder reads each segment's own version and decodes
	// the absent fields as empty, and Open seals a pre-3 tail segment by rotating before any new
	// record is appended, so no segment ever mixes formats.
	// Version 4 extended update_market with the draft-only configuration fields.
	formatVersion = 4
	// minFormatVersion is the oldest segment format this build still reads.
	minFormatVersion = 2
	// magic marks a Clobber journal segment, so a wrong file fails immediately and loudly
	// rather than decoding into nonsense.
	magic = "CLBRJRNL"
)

var (
	// ErrCorrupt means a record did not survive its checksum. On the tail of the last segment
	// that is an interrupted write and is truncated; anywhere else it is real corruption.
	ErrCorrupt = errors.New("journal: corrupt record")
	// ErrShort means the record ended sooner than its own length said, the usual shape of a
	// process killed mid write.
	ErrShort = wire.ErrShort
)

// EncodeCommand appends the encoding of a command to dst and returns the extended slice.
func EncodeCommand(dst []byte, c engine.Command) ([]byte, error) {
	e := wire.Encoder{B: dst}
	e.Uint(c.Seq)
	e.Str(string(c.Tenant))
	e.Int(c.IssuedAt)
	e.Str(string(c.ID))
	// Format 3 appended the idempotency fields to the header. The hash is present exactly when
	// the key is: an empty key means the request carried no idempotency and pays one byte, not
	// thirty three. The kind stays the last header field, right before the body it names.
	e.Str(c.IdemKey)
	if c.IdemKey != "" {
		e.Str(string(c.RequestHash[:]))
	}
	e.Uint(uint64(c.Kind()))

	switch b := c.Body.(type) {
	case engine.CreateMarket:
		e.Str(string(b.Market))
		e.Str(b.Symbol)
		e.Uint(uint64(b.MarketKd))
		e.Uint(uint64(b.Status))
		e.Str(string(b.SettlementCurrency))
		e.Str(string(b.BaseCurrency))
		e.Int(int64(b.TickSize))
		e.Int(int64(b.LotSize))
		e.Uint(uint64(b.QtyScale))
		e.Int(int64(b.MinPrice))
		e.Int(int64(b.MaxPrice))
		e.Int(int64(b.MakerFeeBps))
		e.Int(int64(b.TakerFeeBps))
		e.Int(b.ClosesAt)
		e.StrMap(b.Metadata)
	case engine.UpdateMarket:
		e.Str(string(b.Market))
		if b.Status == nil {
			e.Bool(false)
		} else {
			e.Bool(true)
			e.Uint(uint64(*b.Status))
		}
		e.OptInt(b.ClosesAt)
		e.OptInt32(b.MakerFeeBps)
		e.OptInt32(b.TakerFeeBps)
		e.StrMap(b.Metadata)
		e.Str(b.HaltReason)
		// The draft configuration edits, format version 4. Strings encode presence as a bool
		// then the value, the same convention Status uses.
		optStr := func(v *string) {
			if v == nil {
				e.Bool(false)
			} else {
				e.Bool(true)
				e.Str(*v)
			}
		}
		optStr((*string)(b.Symbol))
		if b.MarketKd == nil {
			e.Bool(false)
		} else {
			e.Bool(true)
			e.Uint(uint64(*b.MarketKd))
		}
		optStr((*string)(b.SettlementCurrency))
		optStr((*string)(b.BaseCurrency))
		e.OptInt((*int64)(b.TickSize))
		e.OptInt((*int64)(b.LotSize))
		if b.QtyScale == nil {
			e.Bool(false)
		} else {
			e.Bool(true)
			e.Uint(uint64(*b.QtyScale))
		}
		e.OptInt((*int64)(b.MinPrice))
		e.OptInt((*int64)(b.MaxPrice))
	case engine.CreateAccount:
		e.Str(string(b.Account))
		e.Str(b.Reference)
	case engine.Credit:
		e.Str(string(b.Account))
		e.Str(string(b.Currency))
		e.Int(int64(b.Amount))
		e.Str(b.Reason)
	case engine.PlaceOrder:
		e.Str(string(b.Order))
		e.Str(string(b.Account))
		e.Str(string(b.Market))
		e.Uint(uint64(b.Side))
		e.Uint(uint64(b.OrderTp))
		e.Int(int64(b.Price))
		e.Int(int64(b.Qty))
		e.Uint(uint64(b.TIF))
		e.Bool(b.PostOnly)
		e.Bool(b.ReduceOnly)
		e.Uint(uint64(b.STP))
		e.Str(b.ClientOrderID)
		e.Int(b.ExpiresAt)
		e.Int(int64(b.MaxSlippageBps))
	case engine.CancelOrder:
		e.Str(string(b.Order))
		e.Str(string(b.Account))
	case engine.CancelAll:
		e.Str(string(b.Account))
		e.Str(string(b.Market))
	case engine.ResolveMarket:
		e.Str(string(b.Market))
		e.Uint(uint64(b.Outcome.Kind))
		e.Int(int64(b.Outcome.Value))
		e.Bool(b.CancelResting)
		e.Str(b.EvidenceURL)
	case engine.Tick:
		// Nothing of its own: the timestamp it carries is in the header, which is the whole
		// point of the command.
	case engine.SetLimits:
		e.Int(int64(b.Limits.MaxMarkets))
		e.Int(int64(b.Limits.MaxAccounts))
		e.Int(int64(b.Limits.MaxOpenOrders))
		e.Int(int64(b.Limits.MaxOpenOrdersPerMarket))
	case engine.CreateAPIKey:
		e.Str(string(b.Key))
		e.Str(string(b.Hash[:]))
		e.Uint(uint64(b.Role))
		e.Bool(b.Live)
	case engine.RevokeAPIKey:
		e.Str(string(b.Key))
	case engine.ConfigureCurrency:
		e.Str(string(b.Code))
		e.Uint(uint64(b.Scale))
		e.Str(b.Name)
	case engine.CreateWebhook:
		e.Str(string(b.Webhook))
		e.Str(b.URL)
		e.Uint(uint64(len(b.Events)))
		for _, ev := range b.Events {
			e.Str(ev)
		}
		e.Str(b.Description)
	case engine.DeleteWebhook:
		e.Str(string(b.Webhook))
	case engine.MergeTenant:
		e.Str(string(b.Snapshot))
	case engine.EvictTenant:
		e.Str(string(b.Tenant))
	default:
		return nil, fmt.Errorf("journal: cannot encode command kind %v", c.Kind())
	}
	return e.B, nil
}

// DecodeCommand reads back exactly what EncodeCommand wrote, in the current format.
func DecodeCommand(src []byte) (engine.Command, error) {
	return decodeCommandAt(formatVersion, src)
}

// decodeCommandAt decodes one record written under the given segment format version. The version
// comes from the segment's own header, which is how format 2 segments stay readable: their records
// simply lack the idempotency fields, and absent decodes as empty.
func decodeCommandAt(version byte, src []byte) (engine.Command, error) {
	d := wire.Decoder{B: src}
	c := engine.Command{}
	c.Seq = d.Uint()
	c.Tenant = engine.TenantID(d.Str())
	c.IssuedAt = d.Int()
	c.ID = engine.CommandID(d.Str())
	if version >= 3 {
		c.IdemKey = d.Str()
		if c.IdemKey != "" {
			h := d.Str()
			if d.Err == nil && len(h) != len(c.RequestHash) {
				return c, fmt.Errorf("journal: command request hash is %d bytes, want %d",
					len(h), len(c.RequestHash))
			}
			copy(c.RequestHash[:], h)
		}
	}
	kind := engine.CommandKind(d.Uint())
	if d.Err != nil {
		return c, d.Err
	}

	switch kind {
	case engine.CmdCreateMarket:
		b := engine.CreateMarket{}
		b.Market = engine.MarketID(d.Str())
		b.Symbol = d.Str()
		b.MarketKd = engine.MarketKind(d.Byte())
		b.Status = engine.MarketStatus(d.Byte())
		b.SettlementCurrency = engine.CurrencyCode(d.Str())
		b.BaseCurrency = engine.CurrencyCode(d.Str())
		b.TickSize = engine.Price(d.Int())
		b.LotSize = engine.Qty(d.Int())
		b.QtyScale = d.Byte()
		b.MinPrice = engine.Price(d.Int())
		b.MaxPrice = engine.Price(d.Int())
		b.MakerFeeBps = int32(d.Int())
		b.TakerFeeBps = int32(d.Int())
		b.ClosesAt = d.Int()
		b.Metadata = d.StrMap()
		c.Body = b
	case engine.CmdUpdateMarket:
		b := engine.UpdateMarket{}
		b.Market = engine.MarketID(d.Str())
		if d.Bool() {
			st := engine.MarketStatus(d.Byte())
			b.Status = &st
		}
		b.ClosesAt = d.OptInt()
		b.MakerFeeBps = d.OptInt32()
		b.TakerFeeBps = d.OptInt32()
		b.Metadata = d.StrMap()
		b.HaltReason = d.Str()
		if version >= 4 {
			optStr := func() *string {
				if !d.Bool() {
					return nil
				}
				v := d.Str()
				return &v
			}
			b.Symbol = optStr()
			if d.Bool() {
				k := engine.MarketKind(d.Byte())
				b.MarketKd = &k
			}
			b.SettlementCurrency = (*engine.CurrencyCode)(optStr())
			b.BaseCurrency = (*engine.CurrencyCode)(optStr())
			b.TickSize = (*engine.Price)(d.OptInt())
			b.LotSize = (*engine.Qty)(d.OptInt())
			if d.Bool() {
				sc := d.Byte()
				b.QtyScale = &sc
			}
			b.MinPrice = (*engine.Price)(d.OptInt())
			b.MaxPrice = (*engine.Price)(d.OptInt())
		}
		c.Body = b
	case engine.CmdCreateAccount:
		b := engine.CreateAccount{}
		b.Account = engine.AccountID(d.Str())
		b.Reference = d.Str()
		c.Body = b
	case engine.CmdCredit:
		b := engine.Credit{}
		b.Account = engine.AccountID(d.Str())
		b.Currency = engine.CurrencyCode(d.Str())
		b.Amount = engine.Amount(d.Int())
		b.Reason = d.Str()
		c.Body = b
	case engine.CmdPlaceOrder:
		b := engine.PlaceOrder{}
		b.Order = engine.OrderID(d.Str())
		b.Account = engine.AccountID(d.Str())
		b.Market = engine.MarketID(d.Str())
		b.Side = engine.Side(d.Byte())
		b.OrderTp = engine.OrderType(d.Byte())
		b.Price = engine.Price(d.Int())
		b.Qty = engine.Qty(d.Int())
		b.TIF = engine.TimeInForce(d.Byte())
		b.PostOnly = d.Bool()
		b.ReduceOnly = d.Bool()
		b.STP = engine.SelfTradePrevention(d.Byte())
		b.ClientOrderID = d.Str()
		b.ExpiresAt = d.Int()
		b.MaxSlippageBps = int32(d.Int())
		c.Body = b
	case engine.CmdCancelOrder:
		b := engine.CancelOrder{}
		b.Order = engine.OrderID(d.Str())
		b.Account = engine.AccountID(d.Str())
		c.Body = b
	case engine.CmdCancelAll:
		b := engine.CancelAll{}
		b.Account = engine.AccountID(d.Str())
		b.Market = engine.MarketID(d.Str())
		c.Body = b
	case engine.CmdResolveMarket:
		b := engine.ResolveMarket{}
		b.Market = engine.MarketID(d.Str())
		b.Outcome.Kind = engine.OutcomeKind(d.Byte())
		b.Outcome.Value = engine.Price(d.Int())
		b.CancelResting = d.Bool()
		b.EvidenceURL = d.Str()
		c.Body = b
	case engine.CmdTick:
		c.Body = engine.Tick{}
	case engine.CmdSetLimits:
		b := engine.SetLimits{}
		b.Limits.MaxMarkets = int(d.Int())
		b.Limits.MaxAccounts = int(d.Int())
		b.Limits.MaxOpenOrders = int(d.Int())
		b.Limits.MaxOpenOrdersPerMarket = int(d.Int())
		c.Body = b
	case engine.CmdCreateAPIKey:
		b := engine.CreateAPIKey{}
		b.Key = engine.KeyID(d.Str())
		// The hash is fixed width by construction; a record that says otherwise did not come
		// from this encoder.
		h := d.Str()
		if d.Err == nil && len(h) != len(b.Hash) {
			return c, fmt.Errorf("journal: create_api_key hash is %d bytes, want %d",
				len(h), len(b.Hash))
		}
		copy(b.Hash[:], h)
		b.Role = engine.KeyRole(d.Byte())
		b.Live = d.Bool()
		c.Body = b
	case engine.CmdRevokeAPIKey:
		b := engine.RevokeAPIKey{}
		b.Key = engine.KeyID(d.Str())
		c.Body = b
	case engine.CmdCreateWebhook:
		b := engine.CreateWebhook{}
		b.Webhook = engine.WebhookID(d.Str())
		b.URL = d.Str()
		if n := d.Count(); n > 0 && d.Err == nil {
			b.Events = make([]string, 0, n)
			for ; n > 0 && d.Err == nil; n-- {
				b.Events = append(b.Events, d.Str())
			}
		}
		b.Description = d.Str()
		c.Body = b
	case engine.CmdDeleteWebhook:
		b := engine.DeleteWebhook{}
		b.Webhook = engine.WebhookID(d.Str())
		c.Body = b
	case engine.CmdMergeTenant:
		b := engine.MergeTenant{}
		b.Snapshot = []byte(d.Str())
		c.Body = b
	case engine.CmdEvictTenant:
		b := engine.EvictTenant{}
		b.Tenant = engine.TenantID(d.Str())
		c.Body = b
	case engine.CmdConfigureCurrency:
		b := engine.ConfigureCurrency{}
		b.Code = engine.CurrencyCode(d.Str())
		b.Scale = d.Byte()
		b.Name = d.Str()
		c.Body = b
	default:
		return c, fmt.Errorf("journal: unknown command kind %d, refusing to guess", kind)
	}
	if err := d.Done(); err != nil {
		return c, fmt.Errorf("journal: decoding %v: %w", kind, err)
	}
	return c, nil
}
