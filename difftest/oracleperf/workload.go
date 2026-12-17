package main

import (
	"bufio"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strconv"
	"strings"
)

// The workload, defined once and read by both harnesses.
//
// The whole point of this comparison is that the two engines see the same order flow. The only way
// to be sure of that is to generate it once, write it to a file, and have both harnesses read the
// file. Nothing is generated inside either harness, so there is no chance of two generators drifting
// apart, and the file itself can be inspected by anyone who wants to check what was measured.
//
// The flow stays inside the subset the two engines share, which difftest/QUIRKS.md sets out:
// a currency pair market, one lot per base unit and one price step per quote minor unit, zero fees,
// limit orders that are good till cancelled or immediate or cancel, and accounts that only ever sit
// on one side so that neither engine's self trade handling is exercised (exchange-core has none).
//
// File format, one command per line:
//
//	# key=value ...          header, ignored by the parsers except for documentation
//	P <id> <uid> <B|S> <price> <qty> <G|I>
//	C <id> <uid>
//	MEASURE                  everything before this is setup, everything after is measured
//
// Deliberately not JSON: parsing is outside the measured section on both sides, but a format this
// plain removes any argument about one harness paying a parsing cost the other does not.

type cmdOp byte

const (
	opPlace  cmdOp = 'P'
	opCancel cmdOp = 'C'
)

// Cmd is one command in the flow.
type Cmd struct {
	Op    cmdOp
	ID    int64
	UID   int32
	Side  byte // 'B' or 'S'
	Price int64
	Qty   int64
	TIF   byte // 'G' or 'I'
}

// Workload is a generated flow with the world it needs around it.
type Workload struct {
	Name     string
	Seed     int64
	Buyers   int
	Sellers  int
	Funding  int64
	MinPrice int64
	MaxPrice int64
	Mid      int64
	Setup    []Cmd
	Measured []Cmd
}

// uid numbering: buyers are 1..Buyers, sellers are 1001..1000+Sellers. Both engines use the same
// numbers, so an account means the same thing on both sides.
const sellerBase = 1000

func (w *Workload) buyerUID(i int) int32  { return int32(1 + i) }
func (w *Workload) sellerUID(i int) int32 { return int32(sellerBase + 1 + i) }

// UIDs lists every account in the workload, buyers first.
func (w *Workload) UIDs() []int32 {
	out := make([]int32, 0, w.Buyers+w.Sellers)
	for i := 0; i < w.Buyers; i++ {
		out = append(out, w.buyerUID(i))
	}
	for i := 0; i < w.Sellers; i++ {
		out = append(out, w.sellerUID(i))
	}
	return out
}

// Resting answers whether an order is still on the book. A generator without one is engine blind:
// it cancels orders that have already filled, and both engines refuse those identically, which is
// fair but means a large part of the measured stream is the unknown order path rather than the
// cancel path. With one, the generator only cancels what is really there. The stream is still a
// plain list of commands in a file, and both harnesses still replay exactly the same list.
type Resting func(id int64) bool

// GenMarket produces flow shaped like a market rather than like a random number generator: mostly
// passive quotes clustered at the touch, a large minority of cancels (cancels outnumber trades on
// any real venue), and a minority of aggressive orders that cross, some of which sweep several
// levels. The mid walks, so the book wanders instead of sitting on one price forever.
func GenMarket(name string, seed int64, n, buyers, sellers int) *Workload {
	return GenMarketWith(name, seed, n, buyers, sellers, nil, nil)
}

// GenMarketWith is GenMarket with two hooks: emit is called with every command as it is generated,
// so a caller can drive a real engine alongside, and resting answers what is still on the book.
func GenMarketWith(name string, seed int64, n, buyers, sellers int, emit func(Cmd), resting Resting) *Workload {
	w := &Workload{
		Name: name, Seed: seed, Buyers: buyers, Sellers: sellers,
		Funding: 1_000_000_000_000_000, MinPrice: 1, MaxPrice: 1_000_000, Mid: 100_000,
	}
	rng := rand.New(rand.NewSource(seed))
	mid := w.Mid
	var nextID int64 = 1

	// live is what the generator believes is resting. Without a resting hook that belief is never
	// checked, so some of these will have filled by the time they are cancelled and both engines
	// refuse them identically.
	type liveOrder struct {
		id  int64
		uid int32
	}
	live := make([]liveOrder, 0, n)

	qty := func() int64 {
		if rng.Intn(10) == 0 {
			return int64(20 + rng.Intn(80))
		}
		return int64(1 + rng.Intn(20))
	}
	clamp := func(p int64) int64 {
		if p < w.MinPrice {
			return w.MinPrice
		}
		if p > w.MaxPrice {
			return w.MaxPrice
		}
		return p
	}

	isResting := func(id int64) bool {
		if resting == nil {
			return true
		}
		return resting(id)
	}

	out := make([]Cmd, 0, n)
	for len(out) < n {
		// The mid drifts, slowly, so levels are contested rather than each order landing on a
		// price of its own.
		if rng.Intn(64) == 0 {
			mid = clamp(mid + int64(rng.Intn(3)) - 1)
		}

		roll := rng.Intn(100)
		switch {
		case roll < 35 && len(live) > 0:
			// Drop what has already gone before choosing, so the cancel is a real cancel. With no
			// resting hook this loop does nothing and the generator stays engine blind.
			for len(live) > 0 && !isResting(live[len(live)-1].id) {
				live = live[:len(live)-1]
			}
			if len(live) == 0 {
				continue
			}
			i := rng.Intn(len(live))
			o := live[i]
			live[i] = live[len(live)-1]
			live = live[:len(live)-1]
			if !isResting(o.id) {
				continue
			}
			c := Cmd{Op: opCancel, ID: o.id, UID: o.uid}
			out = append(out, c)
			if emit != nil {
				emit(c)
			}

		case roll < 80:
			// A passive quote near the touch. Mostly one to five ticks away, occasionally
			// further out, which is what puts several orders on one level.
			d := int64(1 + rng.Intn(5))
			if rng.Intn(5) == 0 {
				d = int64(1 + rng.Intn(25))
			}
			buy := rng.Intn(2) == 0
			c := Cmd{Op: opPlace, ID: nextID, Qty: qty(), TIF: 'G'}
			if buy {
				c.Side, c.UID, c.Price = 'B', w.buyerUID(rng.Intn(buyers)), clamp(mid-d)
			} else {
				c.Side, c.UID, c.Price = 'S', w.sellerUID(rng.Intn(sellers)), clamp(mid+d)
			}
			nextID++
			live = append(live, liveOrder{c.ID, c.UID})
			out = append(out, c)
			if emit != nil {
				emit(c)
			}

		default:
			// An aggressor. It reaches through the touch by a few ticks; a minority are large
			// enough to clear several levels, which is the transition most likely to leave a
			// book in a state nobody tested.
			through := int64(rng.Intn(5))
			buy := rng.Intn(2) == 0
			q := qty()
			if rng.Intn(7) == 0 {
				q = int64(60 + rng.Intn(120))
			}
			tif := byte('G')
			if rng.Intn(3) == 0 {
				tif = 'I'
			}
			c := Cmd{Op: opPlace, ID: nextID, Qty: q, TIF: tif}
			if buy {
				c.Side, c.UID, c.Price = 'B', w.buyerUID(rng.Intn(buyers)), clamp(mid+through)
			} else {
				c.Side, c.UID, c.Price = 'S', w.sellerUID(rng.Intn(sellers)), clamp(mid-through)
			}
			nextID++
			if tif == 'G' {
				live = append(live, liveOrder{c.ID, c.UID})
			}
			out = append(out, c)
			if emit != nil {
				emit(c)
			}
		}
	}
	w.Measured = out
	return w
}

// GenLegacy reproduces, command for command, the flow the repository's own perf number is measured
// on (difftest/perf_test.go, perfOrder with a spread of 50). It is here so that the comparison can
// report the same workload the existing figure comes from, and so that anyone can check what that
// workload actually contains: buys are always below 100,000 and sells always at or above it, so
// nothing ever crosses and nothing ever fills.
func GenLegacy(name string, n, accounts int) *Workload {
	w := &Workload{
		Name: name, Buyers: accounts, Sellers: 0,
		Funding: 1_000_000_000_000_000, MinPrice: 1, MaxPrice: 10_000_000, Mid: 100_000,
	}
	const spread = 50
	w.Measured = make([]Cmd, 0, n)
	for i := 0; i < n; i++ {
		c := Cmd{
			Op: opPlace, ID: int64(i + 1), UID: w.buyerUID(i % accounts), Side: 'B',
			Price: 100_000 - int64(i%spread), Qty: int64(1 + i%20), TIF: 'G',
		}
		if i%2 == 0 {
			c.Side = 'S'
			c.Price = 100_000 + int64(i%spread)
		}
		w.Measured = append(w.Measured, c)
	}
	return w
}

// GenDepth builds the book depth case: a setup section that rests exactly depth orders spread over
// many price levels, then a measured section that places more of the same. Nothing ever crosses, so
// what is measured is the cost of inserting into a book that already holds depth orders, which is
// the claim worth testing (that the cost does not move between ten resting orders and a hundred
// thousand).
func GenDepth(name string, seed int64, depth, sample, buyers, sellers int) *Workload {
	w := &Workload{
		Name: name, Seed: seed, Buyers: buyers, Sellers: sellers,
		Funding: 1_000_000_000_000_000, MinPrice: 1, MaxPrice: 1_000_000, Mid: 50_000,
	}
	// Buy side only, well below any ask (there are none), spread over 5,000 levels.
	order := func(i int) Cmd {
		return Cmd{
			Op: opPlace, ID: int64(i + 1), UID: w.buyerUID(i % buyers), Side: 'B',
			Price: 50_000 - int64(i%5_000), Qty: int64(1 + i%20), TIF: 'G',
		}
	}
	w.Setup = make([]Cmd, 0, depth)
	for i := 0; i < depth; i++ {
		w.Setup = append(w.Setup, order(i))
	}
	w.Measured = make([]Cmd, 0, sample)
	for i := 0; i < sample; i++ {
		w.Measured = append(w.Measured, order(depth+i))
	}
	return w
}

// Write serialises a workload.
func (w *Workload) Write(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	bw := bufio.NewWriterSize(f, 1<<20)
	fmt.Fprintf(bw, "# clobber vs exchange-core comparable workload v1\n")
	fmt.Fprintf(bw, "# name=%s seed=%d buyers=%d sellers=%d funding=%d minPrice=%d maxPrice=%d mid=%d setup=%d measured=%d\n",
		w.Name, w.Seed, w.Buyers, w.Sellers, w.Funding, w.MinPrice, w.MaxPrice, w.Mid,
		len(w.Setup), len(w.Measured))
	write := func(c Cmd) {
		if c.Op == opCancel {
			bw.WriteString("C ")
			bw.WriteString(strconv.FormatInt(c.ID, 10))
			bw.WriteByte(' ')
			bw.WriteString(strconv.FormatInt(int64(c.UID), 10))
			bw.WriteByte('\n')
			return
		}
		bw.WriteString("P ")
		bw.WriteString(strconv.FormatInt(c.ID, 10))
		bw.WriteByte(' ')
		bw.WriteString(strconv.FormatInt(int64(c.UID), 10))
		bw.WriteByte(' ')
		bw.WriteByte(c.Side)
		bw.WriteByte(' ')
		bw.WriteString(strconv.FormatInt(c.Price, 10))
		bw.WriteByte(' ')
		bw.WriteString(strconv.FormatInt(c.Qty, 10))
		bw.WriteByte(' ')
		bw.WriteByte(c.TIF)
		bw.WriteByte('\n')
	}
	for _, c := range w.Setup {
		write(c)
	}
	bw.WriteString("MEASURE\n")
	for _, c := range w.Measured {
		write(c)
	}
	return bw.Flush()
}

// ReadWorkload parses a workload file. The Go and Java parsers are separate code reading the same
// bytes, which is the only duplication in this harness and the one that cannot be avoided.
func ReadWorkload(path string) (*Workload, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	w := &Workload{}
	sc := bufio.NewScanner(bufio.NewReaderSize(f, 1<<20))
	sc.Buffer(make([]byte, 1<<16), 1<<16)
	measured := false
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		if line[0] == '#' {
			for _, kv := range strings.Fields(strings.TrimPrefix(line, "#")) {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					continue
				}
				n, _ := strconv.ParseInt(v, 10, 64)
				switch k {
				case "name":
					w.Name = v
				case "seed":
					w.Seed = n
				case "buyers":
					w.Buyers = int(n)
				case "sellers":
					w.Sellers = int(n)
				case "funding":
					w.Funding = n
				case "minPrice":
					w.MinPrice = n
				case "maxPrice":
					w.MaxPrice = n
				case "mid":
					w.Mid = n
				}
			}
			continue
		}
		if line == "MEASURE" {
			measured = true
			continue
		}
		fields := strings.Fields(line)
		var c Cmd
		switch fields[0] {
		case "P":
			c.Op = opPlace
			c.ID, _ = strconv.ParseInt(fields[1], 10, 64)
			u, _ := strconv.ParseInt(fields[2], 10, 32)
			c.UID = int32(u)
			c.Side = fields[3][0]
			c.Price, _ = strconv.ParseInt(fields[4], 10, 64)
			c.Qty, _ = strconv.ParseInt(fields[5], 10, 64)
			c.TIF = fields[6][0]
		case "C":
			c.Op = opCancel
			c.ID, _ = strconv.ParseInt(fields[1], 10, 64)
			u, _ := strconv.ParseInt(fields[2], 10, 32)
			c.UID = int32(u)
		default:
			return nil, fmt.Errorf("unknown line %q", line)
		}
		if measured {
			w.Measured = append(w.Measured, c)
		} else {
			w.Setup = append(w.Setup, c)
		}
	}
	if err := sc.Err(); err != nil && err != io.EOF {
		return nil, err
	}
	return w, nil
}
