package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/journal/meter"
	"github.com/clobberhq/clobber/journal/ship"
	"github.com/clobberhq/clobber/journal/tape"
)

// meterWindow builds the window from the flags: a month, or an explicit from and to.
func meterWindow(cfg config) (meter.Window, error) {
	switch {
	case cfg.meterMonth != "" && (cfg.meterFrom != "" || cfg.meterTo != ""):
		return meter.Window{}, fmt.Errorf("clobberd: -meter-month and -meter-from/-meter-to are two ways to say the same thing; pick one")
	case cfg.meterMonth != "":
		return meter.Month(cfg.meterMonth)
	case cfg.meterFrom == "" || cfg.meterTo == "":
		return meter.Window{}, fmt.Errorf("clobberd: -meter needs -meter-month, or both -meter-from and -meter-to")
	}
	from, err := time.Parse(time.RFC3339, cfg.meterFrom)
	if err != nil {
		return meter.Window{}, fmt.Errorf("clobberd: -meter-from must be RFC3339: %w", err)
	}
	to, err := time.Parse(time.RFC3339, cfg.meterTo)
	if err != nil {
		return meter.Window{}, fmt.Errorf("clobberd: -meter-to must be RFC3339: %w", err)
	}
	return meter.Window{From: from.UTC(), To: to.UTC()}, nil
}

// runMeter counts the window and prints it. It opens no journal for writing and starts no engine,
// so it is safe beside a serving cell; -meter-restore is the one branch that writes, and it writes
// only into an empty directory.
//
// The exit status carries the coverage: a window this directory cannot answer for exits non-zero
// with the reason on stderr, because a smaller number printed confidently is the failure mode an
// invoice cannot afford.
func runMeter(cfg config, bucket blob.Store) error {
	w, err := meterWindow(cfg)
	if err != nil {
		return err
	}
	ctx := context.Background()

	if cfg.meterRestore {
		if bucket == nil {
			return fmt.Errorf("clobberd: -meter-restore needs -ship-bucket")
		}
		if entries, rerr := os.ReadDir(cfg.journalDir); rerr == nil && len(entries) > 0 {
			return fmt.Errorf("clobberd: -meter-restore refuses the non-empty directory %s: "+
				"restoring over a cell's data is how a live journal gets clobbered", cfg.journalDir)
		}
		// Which sequence the window opens at is a question for the tape, which can see the
		// shipped epochs; RestoreWindow then stands on the newest snapshot at or below it.
		tp := tape.New(cfg.journalDir, bucket, cfg.shipPrefix)
		seq, ok, serr := tp.SeekTime(ctx, w.From)
		if serr != nil {
			return serr
		}
		if !ok {
			return fmt.Errorf("clobberd: nothing under %s was issued at or after %s, so there is "+
				"no window to restore", cfg.shipPrefix, w.From.Format(time.RFC3339))
		}
		snapSeq, lastSeq, rerr := ship.RestoreWindow(ctx, bucket, cfg.shipPrefix, cfg.journalDir, seq)
		if rerr != nil {
			return rerr
		}
		fmt.Fprintf(cfg.stderr, "restored %s into %s: snapshot %d, last sequence %d\n",
			cfg.shipPrefix, cfg.journalDir, snapSeq, lastSeq)
	}

	res, err := meter.Run(ctx, cfg.journalDir, w)
	if err != nil {
		return err
	}
	if cfg.meterTenant != "" {
		res.Tenants = onlyTenant(res.Tenants, cfg.meterTenant)
		res.Total = 0
		for _, c := range res.Tenants {
			res.Total += c.Trades
		}
	}

	switch cfg.meterFormat {
	case "", "text":
		renderMeterText(cfg, res)
	case "json":
		enc := json.NewEncoder(cfg.stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(meterJSON{Result: res, Digest: res.Digest()}); err != nil {
			return err
		}
	default:
		return fmt.Errorf("clobberd: -meter-format must be text or json, got %q", cfg.meterFormat)
	}

	if !res.Covered {
		return fmt.Errorf("clobberd: this directory does not cover %s: %s", w, res.Coverage)
	}
	return nil
}

// meterJSON is the JSON shape: the result plus the digest, which is derived and therefore not a
// field on the result itself.
type meterJSON struct {
	*meter.Result
	Digest string `json:"digest"`
}

// onlyTenant narrows the report to one tenant. The replay is still whole, because a tenant's state
// is not separable from the log that produced it; only the report narrows.
func onlyTenant(counts []meter.Count, tenant string) []meter.Count {
	for _, c := range counts {
		if string(c.Tenant) == tenant {
			return []meter.Count{c}
		}
	}
	return nil
}

// renderMeterText prints the face of an invoice: what was counted, over what, standing on what,
// and the digest the customer compares against their own run.
func renderMeterText(cfg config, res *meter.Result) {
	w := cfg.stdout
	fmt.Fprintf(w, "clobber meter, trades per tenant\n")
	if cfg.meterMonth != "" {
		fmt.Fprintf(w, "month       %s  (%s)\n", cfg.meterMonth, res.Window)
	} else {
		fmt.Fprintf(w, "window      %s\n", res.Window)
	}
	fmt.Fprintf(w, "source      %s\n", cfg.journalDir)
	fmt.Fprintf(w, "behaviour   %d\n", res.BehaviourVersion)
	if res.StoodOn > 0 {
		fmt.Fprintf(w, "stood on    snapshot seq %d\n", res.StoodOn)
	} else {
		fmt.Fprintf(w, "stood on    the log's origin\n")
	}
	fmt.Fprintf(w, "replayed    seq %d..%d, %d commands\n", res.FirstSeq, res.LastSeq, res.Commands)
	if res.Covered {
		fmt.Fprintf(w, "covered     yes\n")
	} else {
		fmt.Fprintf(w, "covered     NO: %s\n", res.Coverage)
	}
	fmt.Fprintf(w, "\n%-24s %12s %12s %12s\n", "tenant", "trades", "first seq", "last seq")
	for _, c := range res.Tenants {
		fmt.Fprintf(w, "%-24s %12d %12d %12d\n", string(c.Tenant), c.Trades, c.FirstSeq, c.LastSeq)
	}
	fmt.Fprintf(w, "%-24s %12s\n", "", strings.Repeat("-", 12))
	fmt.Fprintf(w, "%-24s %12d\n", "total", res.Total)
	fmt.Fprintf(w, "\ndigest  %s  (the number both sides compare)\n", res.Digest())
}
