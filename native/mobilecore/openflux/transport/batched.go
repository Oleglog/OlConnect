package transport

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openlibrecommunity/olcrtc/mobilecore/openflux/utils"
)

// Defaults for the coalescing layer. Tunable at runtime via env vars so the
// batch size can be matched to the channel's per-message limits without a
// rebuild (OPENFLUX_BATCH_BYTES / OPENFLUX_BATCH_COUNT / OPENFLUX_BATCH_LINGER_MS).
const (
	defaultMaxBatchBytes = 8192
	defaultMaxBatchCount = 64
	defaultLingerMs      = 5
	batchQueueDepth      = 4096
	ctrlQueueDepth       = 64

	// quickLingerMs is the deadline of a batch that carries only small packets.
	// An ACK or a keystroke must not wait the bulk deadline out: every round trip
	// through the tunnel pays it, and TCP slow-start cannot ramp. The bulk
	// deadline stays for data that fills an object.
	quickLingerMs = 50
	// smallPacketBytes divides an interactive packet from a bulk segment: the
	// tunnel's segments are ~1.4 KiB, an ACK is ~50-90 bytes.
	smallPacketBytes = 512
)

// ErrQueueFull is what TrySend returns when the control queue has no room.
var ErrQueueFull = errors.New("batched transport: control queue full")

// BatchedTransport replaces the old per-packet CompressedTransport. It queues
// outgoing tunnel packets, coalesces bursts into a single framed+zstd batch per
// inner transport message, and splits batches back into packets on receive.
//
// This is the symmetric layer: client and exit node must both use it (they do,
// because main.go wraps both the same way).
type BatchedTransport struct {
	Transport

	queue         chan []byte
	lingerMs      int
	maxBatchBytes int
	maxBatchCount int
	// ctrl carries control frames (TrySend) ahead of queued data. A full ctrl
	// drops the frame, so a carrier that takes nothing can never hold the
	// handshake behind a bulk queue.
	ctrl chan []byte

	running atomic.Bool

	mu     sync.RWMutex
	userCb func([]byte)

	// warnNoKey keeps the "peer is encrypting, this side is not" advice to one
	// line: the condition repeats on every frame the peer sends.
	warnNoKey atomic.Bool
}

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// BatchSizeHinter is optionally implemented by inner transports to tell the
// coalescing layer how many bytes fit into one channel message. Mail.ru and
// Bitrix24 chat carriers accept hundreds of KB per message; the 8 KB default
// would spray every TCP segment as its own message and drown in per-message
// pacing. OPENFLUX_BATCH_BYTES still overrides whatever the hint says.
type BatchSizeHinter interface {
	PreferredBatchBytes() int
}

// BatchLingerHinter is optionally implemented by inner transports that need a
// wider coalescing window than the global 5 ms default. A chat carrier that
// spends a fixed budget of messages per connection (Mail.ru: ~25 before the
// 4004 kick) has to put many segments into each message, and at browsing rates
// 5 ms collects one or two. OPENFLUX_BATCH_LINGER_MS still overrides the hint.
type BatchLingerHinter interface {
	PreferredBatchLingerMs() int
}

// batchBytes is the size limit of one coalesced message: the OPENFLUX_BATCH_BYTES
// env var wins, then the carrier's own hint, then the global default. The env
// var is what an experiment on a live stand sets without a rebuild, so it must
// not be silently overruled by a carrier's default operating point.
func batchBytes(inner Transport) int {
	if v := envInt("OPENFLUX_BATCH_BYTES", 0); v > 0 {
		return v
	}
	if hinter, ok := inner.(BatchSizeHinter); ok && hinter.PreferredBatchBytes() > 0 {
		return hinter.PreferredBatchBytes()
	}
	return defaultMaxBatchBytes
}

// batchLingerMs is the deadline of one coalesced message, with the same order of
// precedence: env var, carrier hint, global default. The deadline is what decides
// the object size (carrier bytes/s x linger), and the carrier rate is only
// objects/s x object size, so this number is the throughput knob.
func batchLingerMs(inner Transport) int {
	if v := envInt("OPENFLUX_BATCH_LINGER_MS", 0); v > 0 {
		return v
	}
	if hinter, ok := inner.(BatchLingerHinter); ok && hinter.PreferredBatchLingerMs() > 0 {
		return hinter.PreferredBatchLingerMs()
	}
	return defaultLingerMs
}

func NewBatchedTransport(inner Transport) *BatchedTransport {
	b := &BatchedTransport{
		Transport:     inner,
		queue:         make(chan []byte, batchQueueDepth),
		ctrl:          make(chan []byte, ctrlQueueDepth),
		lingerMs:      batchLingerMs(inner),
		maxBatchBytes: batchBytes(inner),
		maxBatchCount: envInt("OPENFLUX_BATCH_COUNT", defaultMaxBatchCount),
	}
	// One line per process, so a stand run can tell whether the env var it set is
	// the value in force before blaming the carrier for the throughput.
	quick := quickLingerMs
	if b.lingerMs < quick {
		quick = b.lingerMs
	}
	utils.Debugf("[BATCH] batch=%d bytes, linger=%d ms (small packets flush after %d ms), max %d packets",
		b.maxBatchBytes, b.lingerMs, quick, b.maxBatchCount)
	return b
}

func (b *BatchedTransport) Start() error {
	if err := b.Transport.Start(); err != nil {
		return err
	}
	b.running.Store(true)
	go b.flushLoop()
	return nil
}

func (b *BatchedTransport) Stop() error {
	b.running.Store(false)
	return b.Transport.Stop()
}

// Send copies the packet (the caller's buffer is reused by gVisor) and enqueues
// it for batching. A full queue drops the packet; the tunnel's TCP will
// retransmit, same as the old "write queue full" behavior.
func (b *BatchedTransport) Send(data []byte) error {
	p := make([]byte, len(data))
	copy(p, data)
	select {
	case b.queue <- p:
		return nil
	default:
		return fmt.Errorf("batch queue full")
	}
}

// TrySend queues a control frame without blocking or copying: a frame the
// carrier cannot take right now is dropped rather than waiting behind bulk
// data. Callers use it for hello/control frames so a dead carrier cannot stall
// the handshake path for hours.
func (b *BatchedTransport) TrySend(data []byte) error {
	p := make([]byte, len(data))
	copy(p, data)
	select {
	case b.ctrl <- p:
		return nil
	default:
		return ErrQueueFull
	}
}

func (b *BatchedTransport) deliver(pkt []byte) {
	b.mu.RLock()
	cb := b.userCb
	b.mu.RUnlock()
	if cb != nil {
		cb(pkt)
	}
}

func (b *BatchedTransport) Receive(callback func([]byte)) {
	b.mu.Lock()
	b.userCb = callback
	b.mu.Unlock()

	b.Transport.Receive(func(data []byte) {
		if len(data) == 0 {
			return
		}
		// Fallback: if data is from a legacy unbatched peer (marker 0x00, 0x1F, or raw IP 0x45/0x60)
		if data[0] != batchFormatVersion {
			// A peer that runs with -encryption-key while this side does not:
			// the frame is AES-GCM ciphertext, not a packet. Feeding it on used
			// to surface as "l3 drop: bad IPv4 slice (85 bytes)" — 33 bytes of
			// crypto overhead plus the batch — which says nothing about the key.
			if looksLikeEncryptedFrame(data) {
				if b.warnNoKey.CompareAndSwap(false, true) {
					utils.Infof("[BATCH] peer sends AES-GCM frames but this side has no -encryption-key; start both sides with the same key")
				}
				return
			}
			decompressed, err := decompress(data)
			if err != nil {
				b.deliver(data)
				return
			}
			b.deliver(decompressed)
			return
		}

		pkts, err := decodeBatch(data)
		if err != nil {
			utils.Debugf("[BATCH] decode error (%d bytes): %v", len(data), err)
			return
		}
		b.mu.RLock()
		cb := b.userCb
		b.mu.RUnlock()
		if cb == nil {
			return
		}
		for _, p := range pkts {
			cb(p)
		}
	})
}

// lingerFor is the deadline of one batch: the full linger for data that fills an
// object, the quick one for a batch of small packets only. Holding an ACK for the
// bulk deadline costs that deadline on every round trip.
func (b *BatchedTransport) lingerFor(batch [][]byte) time.Duration {
	if b.lingerMs <= 0 {
		return 0
	}
	full := time.Duration(b.lingerMs) * time.Millisecond
	for _, p := range batch {
		if len(p) >= smallPacketBytes {
			return full
		}
	}
	if quick := time.Duration(quickLingerMs) * time.Millisecond; quick < full {
		return quick
	}
	return full
}

func (b *BatchedTransport) flushLoop() {
	for b.running.Load() {
		// Control frames jump the queue: the handshake must never stand behind
		// a bulk queue a stalled carrier is not draining.
		var first []byte
		select {
		case p := <-b.ctrl:
			b.Transport.Send(encodeBatch([][]byte{p}))
			continue
		case first = <-b.queue:
		}
		batch := [][]byte{first}
		size := 2 + len(first)

		// Phase 1: absorb everything already queued (burst coalescing). This
		// alone collapses a window's worth of segments into one message.
	drainNow:
		for size < b.maxBatchBytes && len(batch) < b.maxBatchCount {
			select {
			case p, ok := <-b.queue:
				if !ok {
					b.Transport.Send(encodeBatch(batch))
					return
				}
				batch = append(batch, p)
				size += 2 + len(p)
			default:
				break drainNow
			}
		}

		// Phase 2: linger to catch stragglers arriving just after the burst, so a
		// steady transfer fills the batch instead of spending an event per
		// segment. The deadline depends on what the batch carries: bulk data waits
		// the carrier's window, small packets (an ACK, a keystroke) do not.
		if deadline := b.lingerFor(batch); deadline > 0 && size < b.maxBatchBytes && len(batch) < b.maxBatchCount {
			timer := time.NewTimer(deadline)
		linger:
			for size < b.maxBatchBytes && len(batch) < b.maxBatchCount {
				select {
				case p, ok := <-b.queue:
					if !ok {
						timer.Stop()
						b.Transport.Send(encodeBatch(batch))
						return
					}
					batch = append(batch, p)
					size += 2 + len(p)
				case <-timer.C:
					break linger
				}
			}
			timer.Stop()
		}

		b.Transport.Send(encodeBatch(batch))
	}
}
