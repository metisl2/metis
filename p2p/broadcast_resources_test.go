package p2p

import (
	"runtime"
	"runtime/metrics"
	"slices"
	"testing"
	"time"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
)

// Run alone for a process-wide sample including the eight QUIC receivers.
// These counters are observations, never absolute performance assertions.
func TestBroadcastResources(t *testing.T) {
	sender := newTransportPeer(t)
	peers := make([]*Host, 8)
	for i := range peers {
		peers[i] = newTransportPeer(t)
		connectStatus(t, sender, peers[i])
	}
	sample := func() (uint64, float64, int) {
		values := []metrics.Sample{{Name: "/gc/heap/allocs:objects"}, {Name: "/sync/mutex/wait/total:seconds"}}
		metrics.Read(values)
		return values[0].Value.Uint64(), values[1].Value.Float64(), runtime.NumGoroutine()
	}
	var latencies []time.Duration
	allocs, wait, tasks := sample()
	for i := range 20 {
		time.Sleep(110 * time.Millisecond)
		head := protocol.Head{H: uint64(i + 1)}
		start := time.Now()
		sender.Update(consensus.RouteAuthority{Head: head})
		for _, p := range peers {
			waitProgress(t, p, sender, head, time.Second)
		}
		latencies = append(latencies, time.Since(start))
	}
	end, elapsed, active := sample()
	slices.Sort(latencies)
	t.Logf("20 broadcasts, 8 recipients, P50 %v P95 %v max %v, %.1f allocations/broadcast, %.3f ms mutex wait total, goroutines %d to %d", latencies[9], latencies[18], latencies[19], float64(end-allocs)/20, (elapsed-wait)*1000, tasks, active)
}
