package journal

import (
	"fmt"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// What an acknowledgement costs. The contract promises a durable ack in single digit milliseconds
// at p99, and this is the number that promise rests on: a command is acknowledged only once its
// bytes are fsynced, so the floor is the storage, not the matching.
//
// BenchmarkAppendSerial is the worst case, one command at a time, one fsync each. It is what a
// quiet cell sees.
//
// BenchmarkAppendConcurrent is the interesting one. Group commit means the fsync a writer waits on
// also covers everyone who arrived while it was in flight, so cost per command falls as load
// rises. A busy cell should be far cheaper per command than a quiet one, and if that is not what
// these two numbers say, the group commit is not working.

func benchCommand(i int) engine.Command {
	return engine.Command{
		Tenant: "env_sandbox", ID: engine.CommandID(fmt.Sprintf("req_%d", i)), IssuedAt: int64(i),
		Body: engine.PlaceOrder{
			Order: engine.OrderID(fmt.Sprintf("ord_%d", i)), Account: "acc_1",
			Market: "mkt_1", Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit,
			TIF: engine.TIFGTC, Price: 61, Qty: 250, ClientOrderID: "alice-bid-0001",
		},
	}
}

func BenchmarkAppendSerial(b *testing.B) {
	j, err := Open(b.TempDir())
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer j.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := j.Append(benchCommand(i)); err != nil {
			b.Fatalf("append: %v", err)
		}
	}
}

func BenchmarkAppendConcurrent(b *testing.B) {
	for _, writers := range []int{2, 8, 32, 64, 128} {
		b.Run(fmt.Sprint(writers, " writers"), func(b *testing.B) {
			j, err := Open(b.TempDir())
			if err != nil {
				b.Fatalf("open: %v", err)
			}
			defer j.Close()

			each := b.N / writers
			if each == 0 {
				each = 1
			}
			b.ReportAllocs()
			b.ResetTimer()

			var wg sync.WaitGroup
			for w := 0; w < writers; w++ {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					for i := 0; i < each; i++ {
						if _, err := j.Append(benchCommand(w*each + i)); err != nil {
							b.Errorf("append: %v", err)
							return
						}
					}
				}(w)
			}
			wg.Wait()
		})
	}
}

// BenchmarkEncodeCommand isolates the encoding from the disk, which is the part we control.
func BenchmarkEncodeCommand(b *testing.B) {
	cmd := benchCommand(1)
	buf := make([]byte, 0, 256)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var err error
		buf, err = EncodeCommand(buf[:0], cmd)
		if err != nil {
			b.Fatalf("encode: %v", err)
		}
	}
}

func BenchmarkDecodeCommand(b *testing.B) {
	encoded, err := EncodeCommand(nil, benchCommand(1))
	if err != nil {
		b.Fatalf("encode: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := DecodeCommand(encoded); err != nil {
			b.Fatalf("decode: %v", err)
		}
	}
}
