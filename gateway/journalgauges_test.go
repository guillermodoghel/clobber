package gateway

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// The group commit shows up on /metrics as a histogram plus two counters, and they agree with
// each other: the commands the fsyncs made durable are the commands the cell journaled.
func TestFsyncGaugesRenderTheGroupCommit(t *testing.T) {
	c, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer c.Close()

	const n = 8
	for i := 0; i < n; i++ {
		if _, err := c.Submit(context.Background(), engine.Command{
			Tenant: "t_fsync",
			Body: engine.CreateAccount{
				Account:   engine.AccountID("acc_" + strconv.Itoa(i)),
				Reference: "user_" + strconv.Itoa(i),
			},
		}); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
	}

	var buf bytes.Buffer
	c.Metrics().Render(&buf)
	out := buf.String()

	for _, name := range []string{
		"clobber_fsyncs_total",
		"clobber_group_commit_commands_total",
	} {
		if !strings.Contains(out, "# TYPE "+name+" gauge\n") {
			t.Fatalf("%s is not in the exposition:\n%s", name, out)
		}
	}
	if !strings.Contains(out, "# TYPE clobber_fsync_seconds histogram\n") {
		t.Fatalf("clobber_fsync_seconds is not a histogram in the exposition:\n%s", out)
	}
	if !strings.Contains(out, "clobber_fsync_seconds_bucket{le=\"+Inf\"}") {
		t.Fatalf("clobber_fsync_seconds has no +Inf bucket:\n%s", out)
	}
	if !strings.Contains(out, "clobber_fsync_seconds_sum ") {
		t.Fatalf("clobber_fsync_seconds has no _sum:\n%s", out)
	}
	if !strings.Contains(out, "clobber_fsync_seconds_count ") {
		t.Fatalf("clobber_fsync_seconds has no _count:\n%s", out)
	}
	if got := journalGaugeValue(t, out, "clobber_group_commit_commands_total"); got != n {
		t.Fatalf("commands made durable %v, the cell journaled %d", got, n)
	}
	if got := journalGaugeValue(t, out, "clobber_fsyncs_total"); got < 1 || got > n {
		t.Fatalf("fsyncs %v, want between 1 and %d", got, n)
	}
	// Every value has to be finite: Datadog refuses a whole payload over one that is not, and
	// Prometheus parses the exposition strictly.
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "clobber_fsync") || strings.HasPrefix(line, "clobber_group_commit") {
			if strings.Contains(line, "NaN") || strings.Contains(line, "Inf") && !strings.Contains(line, "le=\"+Inf\"") {
				t.Fatalf("non-finite reading: %q", line)
			}
		}
	}
}

// The ingress scheduler (W5-A1) sits between the caller and journal.AppendFunc, and pump must not
// become a second place that serializes appends: the journal already lets concurrent callers land
// in one fsync (group commit, DECISIONS 2026-08-03), and that is the property a gp3 cell's
// throughput depends on. This holds on main, before the scheduler existed, because many request
// goroutines called AppendFunc directly and raced for the journal's lock; it has to keep holding
// with the scheduler in front, which is what pump's own goroutine per request (bounded by
// ingressInFlight) is for.
func TestCellGroupCommitStillBatches(t *testing.T) {
	// Lo que mide este test no es correccion, es una RELACION entre dos velocidades de la
	// maquina: cuantos comandos alcanzan a llegar los writers mientras dura un fsync. El
	// batching que exige aparece cuando la CPU produce mas rapido de lo que el disco sincroniza.
	// Dale una CPU lo bastante lenta frente a su disco y los 32 writers no llegan a solaparse
	// dentro de una ventana, cada comando se lleva su propio fsync, y el test se pone rojo sin
	// que haya cambiado una linea del journal.
	//
	// Eso dejo de ser hipotetico el 2026-09-15, cuando el fast lane se mudo a la caja de casa
	// (Celeron N3050, dos cores) por la cuota de Actions: es el unico test de toda la suite que
	// se cae ahi. La alternativa era leer el rojo a mano todas las veces, que es como se aprende
	// a ignorar el CI entero.
	//
	// El guard es explicito y no automatico a proposito: nada mide "que tan lenta es esta
	// maquina" por su cuenta, porque un umbral adivinado se apaga solo el dia que importa. Lo
	// prende quien sabe donde esta corriendo, en el .env del runner de esa caja.
	if os.Getenv("CLOBBER_SLOW_HOST") != "" {
		t.Skip("CLOBBER_SLOW_HOST: el batching del group commit depende de que la CPU gane " +
			"al fsync, y en este host no gana. Se salta aca, no en GitHub ni en la laptop.")
	}
	c, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer c.Close()

	const writers, perWriter = 32, 8
	const total = writers * perWriter
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				_, err := c.Submit(context.Background(), engine.Command{
					Tenant: "t_batch",
					Body: engine.CreateAccount{
						Account:   engine.AccountID(fmt.Sprintf("acc_%d_%d", w, i)),
						Reference: fmt.Sprintf("user_%d_%d", w, i),
					},
				})
				if err != nil {
					t.Errorf("submit %d/%d: %v", w, i, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	var buf bytes.Buffer
	c.Metrics().Render(&buf)
	out := buf.String()

	commands := journalGaugeValue(t, out, "clobber_group_commit_commands_total")
	if commands != float64(total) {
		t.Fatalf("commands made durable %v, submitted %d", commands, total)
	}
	fsyncs := journalGaugeValue(t, out, "clobber_fsyncs_total")
	t.Logf("%d commands, %v fsyncs (want under %v, one fsync per command would be %d)",
		total, fsyncs, float64(total)/2, total)
	if fsyncs >= float64(total)/2 {
		t.Fatalf("%d commands took %v fsyncs: the journal stopped batching concurrent appends "+
			"into one group commit (want under %v)", total, fsyncs, float64(total)/2)
	}
}

// journalGaugeValue reads one unlabelled gauge straight out of the exposition text, so the
// test checks what a scraper would actually read rather than what the sampler returned.
func journalGaugeValue(t *testing.T, exposition, name string) float64 {
	t.Helper()
	for _, line := range strings.Split(exposition, "\n") {
		rest, ok := strings.CutPrefix(line, name+" ")
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(rest, 64)
		if err != nil {
			t.Fatalf("%s: %q does not parse: %v", name, rest, err)
		}
		return v
	}
	t.Fatalf("%s has no sample in:\n%s", name, exposition)
	return 0
}

// The ordering bug this scheduler wiring introduced and then fixed: journalAndEnqueue must not
// let the engine's answer reach the caller until the append that produced it has fully returned,
// fsync included, because AppendFunc's hook fires (and the engine can finish applying) before the
// fsync it precedes. testCallbackDelay stands in for a slow fsync deterministically, without
// needing a slow disk: it sleeps inside that same hook, on the goroutine that is inside
// AppendFunc, after the command has already reached the engine. If loop wrote straight to the
// caller's Request.Result (the bug), the engine could answer and the caller could return during
// that sleep; the fix routes the engine's answer through journalAndEnqueue's own channel first,
// so the caller cannot see it until AppendFunc, delay included, has returned.
func TestCellAckAfterDurability(t *testing.T) {
	c, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer c.Close()

	const delay = 80 * time.Millisecond
	c.testCallbackDelay = delay

	start := time.Now()
	if _, err := c.Submit(context.Background(), engine.Command{
		Tenant: "t_durability",
		Body:   engine.CreateAccount{Account: "acc_1", Reference: "user_1"},
	}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if elapsed := time.Since(start); elapsed < delay {
		t.Fatalf("Submit returned after %v, before the simulated fsync (%v) finished: the ack "+
			"raced ahead of durability", elapsed, delay)
	}
}
