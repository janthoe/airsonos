package ffmpeg

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultPCMChannelCap is the bounded buffer capacity (in 1024-sample PCM frames)
	// between the async stdout reader goroutine and downstream consumers.
	DefaultPCMChannelCap = 64

	// DefaultResetTimeout is how long Reset/Close waits for ffmpeg to exit cleanly
	// after closing stdin before sending SIGKILL.
	DefaultResetTimeout = 250 * time.Millisecond

	// MaxStderrBytes caps retained ffmpeg stderr diagnostics per process.
	MaxStderrBytes = 4096
)

var (
	// ErrDecoderClosed is returned when WriteFrame or Reset is called on a closed AACDecoder.
	ErrDecoderClosed = errors.New("aac decoder is closed")

	// ErrDecoderReset is returned when a concurrent Reset/Close tears down the active subprocess
	// before WriteFrame completes its stdin write.
	ErrDecoderReset = errors.New("aac decoder reset in progress")
)

var mpeg4SampleRates = map[int]int{
	96000: 0,
	88200: 1,
	64000: 2,
	48000: 3,
	44100: 4,
	32000: 5,
	24000: 6,
	22050: 7,
	16000: 8,
	12000: 9,
	11025: 10,
	8000:  11,
	7350:  12,
}

// CheckBinary resolves the ffmpeg executable (defaulting to "ffmpeg" when configuredPath
// is blank) and verifies within 3 seconds that it lists AAC-LC decoder support
// ("aac", "aac_fixed", or "aac_at").
func CheckBinary(configuredPath string) (resolvedPath string, err error) {
	target := strings.TrimSpace(configuredPath)
	if target == "" {
		target = "ffmpeg"
	}

	resolvedPath, err = exec.LookPath(target)
	if err != nil {
		return "", fmt.Errorf(
			"ffmpeg binary %q not found (%w): install ffmpeg, pass --ffmpeg / set ffmpeg_path in config.yaml, or use -p airplay1",
			target, err,
		)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, resolvedPath, "-hide_banner", "-decoders")
	configureProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return "", fmt.Errorf("ffmpeg %q failed running -hide_banner -decoders (%w): %s", resolvedPath, err, msg)
		}
		return "", fmt.Errorf("ffmpeg %q failed running -hide_banner -decoders: %w", resolvedPath, err)
	}

	for _, line := range strings.Split(string(out), "\n") {
		for _, tok := range strings.Fields(line) {
			switch tok {
			case "aac", "aac_fixed", "aac_at":
				return resolvedPath, nil
			}
		}
	}

	return "", fmt.Errorf(
		"ffmpeg %q does not support AAC-LC decoding (missing aac, aac_fixed, or aac_at decoder); install an AAC-capable ffmpeg or use -p airplay1",
		resolvedPath,
	)
}

// BuildADTSHeader constructs a 7-byte MPEG-4 AAC-LC ADTS header (no CRC) for a raw
// AAC Access Unit of frameLen bytes at the given sampleRate and channel count (1 or 2).
func BuildADTSHeader(sampleRate, channels, frameLen int) ([7]byte, error) {
	var hdr [7]byte

	if frameLen <= 0 || frameLen+7 > 8191 {
		return hdr, fmt.Errorf("invalid AAC frame length %d (must be 1..8184)", frameLen)
	}
	if channels != 1 && channels != 2 {
		return hdr, fmt.Errorf("unsupported AAC channel count %d (must be 1 or 2)", channels)
	}
	freqIdx, ok := mpeg4SampleRates[sampleRate]
	if !ok {
		return hdr, fmt.Errorf("unsupported AAC sample rate %d", sampleRate)
	}

	const profile = 1 // AAC-LC (audioObjectType 2 - 1)
	totalLen := 7 + frameLen

	hdr[0] = 0xFF
	hdr[1] = 0xF1 // syncword 0xFFF, ID=0 (MPEG-4), layer=00, protection_absent=1
	hdr[2] = byte((profile << 6) | (freqIdx << 2) | ((channels >> 2) & 0x01))
	hdr[3] = byte(((channels & 0x03) << 6) | ((totalLen >> 11) & 0x03))
	hdr[4] = byte((totalLen >> 3) & 0xFF)
	hdr[5] = byte(((totalLen & 0x07) << 5) | 0x1F)
	hdr[6] = 0xFC

	return hdr, nil
}

// AACDecoder wraps an external ffmpeg subprocess to decode raw AAC-LC frames into
// signed 16-bit little-endian interleaved PCM chunks ([]int16).
type AACDecoder struct {
	ffmpegPath   string
	sampleRate   int
	channels     int
	logger       *slog.Logger
	resetTimeout time.Duration

	opMu sync.Mutex // serializes Reset() and Close() against pcmCh draining/closing
	mu   sync.Mutex // guards closed, proc, and lastStderr; never held across blocking I/O or waits

	closed     bool
	proc       *ffmpegProc
	lastStderr string
	procWG     sync.WaitGroup // tracks all spawned procs (active and tearing down)

	pcmCh     chan []int16
	errCh     chan error
	closeOnce sync.Once
}

type ffmpegProc struct {
	cancel context.CancelFunc
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	writeMu   sync.Mutex // guards scratch and serializes stdin writes
	scratch   []byte
	stdinOnce sync.Once

	stopCh   chan struct{}
	stopOnce sync.Once
	done     chan struct{}

	stderrBuf *ringBuffer
}

func (p *ffmpegProc) stop() {
	p.stopOnce.Do(func() {
		close(p.stopCh)
	})
}

func (p *ffmpegProc) closeStdin() {
	p.stdinOnce.Do(func() {
		_ = p.stdin.Close()
	})
}

func (p *ffmpegProc) isStopped() bool {
	select {
	case <-p.stopCh:
		return true
	default:
		return false
	}
}

// NewAACDecoder creates a lazily-started AAC-LC subprocess decoder.
func NewAACDecoder(ffmpegPath string, sampleRate, channels int, logger *slog.Logger) (*AACDecoder, error) {
	if _, ok := mpeg4SampleRates[sampleRate]; !ok {
		return nil, fmt.Errorf("unsupported AAC sample rate %d", sampleRate)
	}
	if channels != 1 && channels != 2 {
		return nil, fmt.Errorf("unsupported AAC channel count %d (must be 1 or 2)", channels)
	}

	path := strings.TrimSpace(ffmpegPath)
	if path == "" {
		path = "ffmpeg"
	}

	return &AACDecoder{
		ffmpegPath:   path,
		sampleRate:   sampleRate,
		channels:     channels,
		logger:       logger,
		resetTimeout: DefaultResetTimeout,
		pcmCh:        make(chan []int16, DefaultPCMChannelCap),
		errCh:        make(chan error, 1),
	}, nil
}

// WriteFrame prepends an ADTS header to aacPayload and writes it to the ffmpeg stdin pipe,
// lazily spawning the ffmpeg subprocess if needed.
func (d *AACDecoder) WriteFrame(aacPayload []byte) error {
	hdr, err := BuildADTSHeader(d.sampleRate, d.channels, len(aacPayload))
	if err != nil {
		return err
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDecoderClosed
	}
	proc := d.proc
	if proc == nil {
		proc, err = d.startProcLocked()
		if err != nil {
			d.mu.Unlock()
			return err
		}
		d.proc = proc
	}
	d.mu.Unlock()

	proc.writeMu.Lock()
	defer proc.writeMu.Unlock()

	if proc.isStopped() {
		return ErrDecoderReset
	}

	totalLen := len(hdr) + len(aacPayload)
	if cap(proc.scratch) < totalLen {
		proc.scratch = make([]byte, totalLen)
	} else {
		proc.scratch = proc.scratch[:totalLen]
	}
	copy(proc.scratch[:len(hdr)], hdr[:])
	copy(proc.scratch[len(hdr):], aacPayload)

	return writeAll(proc.stdin, proc.scratch)
}

// PCMChan returns the channel delivering decoded PCM frames (1024 * channels samples each).
func (d *AACDecoder) PCMChan() <-chan []int16 {
	return d.pcmCh
}

// ReadPCM waits for the next decoded PCM frame, context cancellation, subprocess error,
// or decoder close (returning io.EOF when closed cleanly).
func (d *AACDecoder) ReadPCM(ctx context.Context) ([]int16, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-d.errCh:
		return nil, err
	case samples, ok := <-d.pcmCh:
		if !ok {
			select {
			case err := <-d.errCh:
				return nil, err
			default:
				return nil, io.EOF
			}
		}
		return samples, nil
	}
}

// Err returns a buffered-1 channel that receives an error if ffmpeg exits unexpectedly
// with a non-zero exit status (never on Reset or Close).
func (d *AACDecoder) Err() <-chan error {
	return d.errCh
}

// Stderr returns up to the last MaxStderrBytes of ffmpeg stderr output from the active
// or most recently exited subprocess.
func (d *AACDecoder) Stderr() string {
	d.mu.Lock()
	proc := d.proc
	last := d.lastStderr
	d.mu.Unlock()

	if proc != nil {
		if s := proc.stderrBuf.String(); s != "" {
			return s
		}
	}
	return last
}

// Reset tears down any active ffmpeg subprocess cleanly, drains stale buffered PCM frames,
// and leaves the decoder ready to spawn a fresh subprocess on the next WriteFrame call.
func (d *AACDecoder) Reset() error {
	d.opMu.Lock()
	defer d.opMu.Unlock()

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDecoderClosed
	}
	proc := d.proc
	d.proc = nil
	d.mu.Unlock()

	if proc != nil {
		d.stopAndWaitProc(proc)
		if s := proc.stderrBuf.String(); s != "" {
			d.mu.Lock()
			d.lastStderr = s
			d.mu.Unlock()
		}
	}

	// Drain any stale decoded PCM frames and stale error notifications while opMu
	// prevents concurrent Close() from closing pcmCh.
	for {
		select {
		case <-d.pcmCh:
		default:
			for {
				select {
				case <-d.errCh:
				default:
					return nil
				}
			}
		}
	}
}

// Close idempotently stops any active subprocess, waits for all subprocesses and reader
// goroutines to exit, and closes PCMChan exactly once.
func (d *AACDecoder) Close() error {
	d.opMu.Lock()
	defer d.opMu.Unlock()

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	proc := d.proc
	d.proc = nil
	d.mu.Unlock()

	if proc != nil {
		d.stopAndWaitProc(proc)
		if s := proc.stderrBuf.String(); s != "" {
			d.mu.Lock()
			d.lastStderr = s
			d.mu.Unlock()
		}
	}

	// Wait for all active and tearing-down subprocesses (including pipe readers)
	// before closing pcmCh so no stdout reader can send to a closed channel.
	d.procWG.Wait()

	d.closeOnce.Do(func() {
		close(d.pcmCh)
	})
	return nil
}

// configureProcessGroup places cmd in its own POSIX process group so context
// cancellation terminates any child processes holding stdout/stderr pipes open.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 250 * time.Millisecond
}

// startProcLocked spawns a new ffmpeg subprocess. Caller must hold d.mu and verify !d.closed.
func (d *AACDecoder) startProcLocked() (*ffmpegProc, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(
		ctx,
		d.ffmpegPath,
		"-hide_banner",
		"-loglevel", "error",
		"-fflags", "nobuffer",
		"-probesize", "32",
		"-analyzeduration", "0",
		"-f", "aac",
		"-i", "pipe:0",
		"-f", "s16le",
		"-ar", strconv.Itoa(d.sampleRate),
		"-ac", strconv.Itoa(d.channels),
		"-flush_packets", "1",
		"pipe:1",
	)
	configureProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("create ffmpeg stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		return nil, fmt.Errorf("create ffmpeg stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		cancel()
		return nil, fmt.Errorf("create ffmpeg stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		cancel()
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}

	d.lastStderr = ""

	proc := &ffmpegProc{
		cancel:    cancel,
		stdin:     stdin,
		stdout:    stdout,
		stderr:    stderr,
		stopCh:    make(chan struct{}),
		done:      make(chan struct{}),
		stderrBuf: newRingBuffer(MaxStderrBytes),
	}

	d.procWG.Add(1)

	var pipeWG sync.WaitGroup
	pipeWG.Add(2)

	go d.readStdoutLoop(proc, &pipeWG)
	go d.readStderrLoop(proc, &pipeWG)
	go d.superviseProc(cmd, proc, &pipeWG)

	return proc, nil
}

func (d *AACDecoder) readStdoutLoop(proc *ffmpegProc, pipeWG *sync.WaitGroup) {
	defer pipeWG.Done()

	frameBytes := 1024 * d.channels * 2
	buf := make([]byte, frameBytes)

	for {
		if proc.isStopped() {
			_, _ = io.Copy(io.Discard, proc.stdout)
			return
		}

		n, err := io.ReadFull(proc.stdout, buf)
		if err != nil {
			if err != io.EOF && err != io.ErrUnexpectedEOF && !proc.isStopped() && d.logger != nil {
				d.logger.Debug("ffmpeg stdout read ended", "err", err)
			}
			return
		}

		samples := make([]int16, n/2)
		for i := range samples {
			samples[i] = int16(binary.LittleEndian.Uint16(buf[i*2 : i*2+2]))
		}

		if proc.isStopped() {
			_, _ = io.Copy(io.Discard, proc.stdout)
			return
		}

		select {
		case d.pcmCh <- samples:
		case <-proc.stopCh:
			_, _ = io.Copy(io.Discard, proc.stdout)
			return
		}
	}
}

func (d *AACDecoder) readStderrLoop(proc *ffmpegProc, pipeWG *sync.WaitGroup) {
	defer pipeWG.Done()
	_, _ = io.Copy(proc.stderrBuf, proc.stderr)
}

func (d *AACDecoder) superviseProc(cmd *exec.Cmd, proc *ffmpegProc, pipeWG *sync.WaitGroup) {
	defer func() {
		proc.cancel()
		close(proc.done)
		d.procWG.Done()
	}()

	// Wait for stdout and stderr readers to reach EOF before calling cmd.Wait()
	// to satisfy os/exec pipe lifetime rules.
	pipeWG.Wait()

	waitErr := cmd.Wait()
	if waitErr != nil && !proc.isStopped() {
		msg := strings.TrimSpace(proc.stderrBuf.String())
		var reportErr error
		if msg != "" {
			reportErr = fmt.Errorf("ffmpeg exited (%w): %s", waitErr, msg)
		} else {
			reportErr = fmt.Errorf("ffmpeg exited: %w", waitErr)
		}
		if d.logger != nil {
			d.logger.Error("ffmpeg subprocess exited unexpectedly", "err", waitErr, "stderr", msg)
		}
		select {
		case d.errCh <- reportErr:
		default:
		}
	}
}

func (d *AACDecoder) stopAndWaitProc(proc *ffmpegProc) {
	proc.stop()
	proc.closeStdin()

	timeout := d.resetTimeout
	if timeout <= 0 {
		timeout = DefaultResetTimeout
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-proc.done:
		return
	case <-timer.C:
		if d.logger != nil {
			d.logger.Warn("ffmpeg did not exit after stdin EOF; sending SIGKILL")
		}
		proc.cancel()
		<-proc.done
	}
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		data = data[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// ringBuffer is a thread-safe fixed-capacity byte ring buffer retaining the
// most recent max bytes written.
type ringBuffer struct {
	mu   sync.Mutex
	buf  []byte
	max  int
	pos  int
	full bool
}

func newRingBuffer(max int) *ringBuffer {
	return &ringBuffer{
		buf: make([]byte, max),
		max: max,
	}
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 || r.max <= 0 {
		return len(p), nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	total := len(p)
	if len(p) >= r.max {
		copy(r.buf, p[len(p)-r.max:])
		r.pos = 0
		r.full = true
		return total, nil
	}

	first := r.max - r.pos
	if first >= len(p) {
		copy(r.buf[r.pos:], p)
		r.pos += len(p)
		if r.pos == r.max {
			r.pos = 0
			r.full = true
		}
		return total, nil
	}

	copy(r.buf[r.pos:], p[:first])
	rem := len(p) - first
	copy(r.buf[0:], p[first:])
	r.pos = rem
	r.full = true
	return total, nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.full {
		return string(r.buf[:r.pos])
	}
	out := make([]byte, r.max)
	n := copy(out, r.buf[r.pos:])
	copy(out[n:], r.buf[:r.pos])
	return string(out)
}
