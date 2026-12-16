package shared

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func testChunkPayload(t *testing.T, size int) []byte {
	t.Helper()
	payload := make([]byte, size)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestCapabilitiesHeaderHelpers(t *testing.T) {
	caps := ParseCapabilities(" frame_chunk_v1 , other,, frame_chunk_v1 ")
	if !caps.Has(CapabilityFrameChunkV1) || !caps.Has("other") || caps.Has("") {
		t.Fatalf("parsed capabilities = %#v", caps)
	}
	if !caps.SupportsFrameChunk() {
		t.Fatal("SupportsFrameChunk = false")
	}
	if (Capabilities(nil)).SupportsFrameChunk() || (Capabilities{}).Has("x") {
		t.Fatal("empty capabilities must not report support")
	}
	if got := FormatCapabilities(" frame_chunk_v1 ", "x", "frame_chunk_v1", ""); got != "frame_chunk_v1,x" {
		t.Fatalf("FormatCapabilities = %q", got)
	}
	if got := ParseCapabilities(""); len(got) != 0 {
		t.Fatalf("ParseCapabilities(empty) = %#v", got)
	}
}

func TestEncodeAndAssembleFrameChunksRoundTrip(t *testing.T) {
	payload := testChunkPayload(t, 2<<20+12345)
	chunks, err := EncodeFrameChunks(payload)
	if err != nil {
		t.Fatalf("EncodeFrameChunks: %v", err)
	}
	if len(chunks) < 2 || len(chunks) > MaxFrameChunks {
		t.Fatalf("chunk count = %d", len(chunks))
	}
	assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
	var assembled []byte
	for i, chunk := range chunks {
		if chunk.Index != i || chunk.Total != len(chunks) || chunk.TotalBytes != len(payload) {
			t.Fatalf("chunk[%d] metadata = %+v", i, chunk)
		}
		if !IsFrameChunk([]byte(mustMarshalChunk(t, chunk))) {
			t.Fatalf("chunk[%d] not detected as frame.chunk", i)
		}
		raw := mustMarshalChunk(t, chunk)
		if len(raw) >= 1<<20 {
			t.Fatalf("chunk[%d] wire size = %d, want < 1MiB", i, len(raw))
		}
		decoded, err := DecodeFrameChunk(raw)
		if err != nil {
			t.Fatalf("DecodeFrameChunk[%d]: %v", i, err)
		}
		out, complete, err := assembler.Accept(decoded)
		if err != nil {
			t.Fatalf("Accept[%d]: %v", i, err)
		}
		if i < len(chunks)-1 && complete {
			t.Fatalf("chunk[%d] completed early", i)
		}
		if complete {
			assembled = out
		}
	}
	if !bytes.Equal(assembled, payload) {
		t.Fatalf("reassembled payload differs: got %d bytes, want %d", len(assembled), len(payload))
	}
	if messages, buffered := assembler.Pending(); messages != 0 || buffered != 0 {
		t.Fatalf("assembler pending = %d/%d, want 0/0", messages, buffered)
	}
}

func mustMarshalChunk(t *testing.T, chunk FrameChunk) []byte {
	t.Helper()
	raw, err := json.Marshal(chunk)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestEncodeFrameChunksLimits(t *testing.T) {
	if _, err := EncodeFrameChunks(nil); !errors.Is(err, ErrChunkInvalid) {
		t.Fatalf("empty payload error = %v, want ErrChunkInvalid", err)
	}
	tooLarge := make([]byte, MaxChunkedMessageBytes+1)
	if _, err := EncodeFrameChunks(tooLarge); !errors.Is(err, ErrChunkTooLarge) {
		t.Fatalf("oversized payload error = %v, want ErrChunkTooLarge", err)
	}
	// 16MiB 上限内可编码且分片数不超过上限。
	atLimit := make([]byte, MaxChunkedMessageBytes)
	chunks, err := EncodeFrameChunks(atLimit)
	if err != nil {
		t.Fatalf("EncodeFrameChunks(16MiB): %v", err)
	}
	if len(chunks) != MaxChunkedMessageBytes/FrameChunkSize || len(chunks) > MaxFrameChunks {
		t.Fatalf("16MiB chunks = %d, want %d", len(chunks), MaxChunkedMessageBytes/FrameChunkSize)
	}
}

func TestFrameChunkValidateRejectsMalformed(t *testing.T) {
	chunks, err := EncodeFrameChunks(testChunkPayload(t, 1024))
	if err != nil {
		t.Fatal(err)
	}
	valid := chunks[0]
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid chunk rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*FrameChunk)
		want   error
	}{
		{"bad type", func(c *FrameChunk) { c.Type = "other" }, ErrChunkInvalid},
		{"bad chunk id", func(c *FrameChunk) { c.ChunkID = "short" }, ErrChunkInvalid},
		{"zero total", func(c *FrameChunk) { c.Total = 0 }, ErrChunkInvalid},
		{"too many chunks", func(c *FrameChunk) { c.Total = MaxFrameChunks + 1 }, ErrChunkTooMany},
		{"negative index", func(c *FrameChunk) { c.Index = -1 }, ErrChunkInvalid},
		{"index out of range", func(c *FrameChunk) { c.Index = 1 }, ErrChunkInvalid},
		{"zero total bytes", func(c *FrameChunk) { c.TotalBytes = 0 }, ErrChunkTooLarge},
		{"oversized total bytes", func(c *FrameChunk) { c.TotalBytes = MaxChunkedMessageBytes + 1 }, ErrChunkTooLarge},
		{"bad sha", func(c *FrameChunk) { c.SHA256 = "zz" }, ErrChunkInvalid},
		{"bad base64", func(c *FrameChunk) { c.Data = "***" }, ErrChunkInvalid},
		{"empty data", func(c *FrameChunk) { c.Data = "" }, ErrChunkInvalid},
		{"chunk data too large", func(c *FrameChunk) {
			c.Data = base64.StdEncoding.EncodeToString(make([]byte, FrameChunkSize+1))
		}, ErrChunkInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chunk := valid
			tc.mutate(&chunk)
			if err := chunk.Validate(); !errors.Is(err, tc.want) {
				t.Fatalf("Validate error = %v, want %v", err, tc.want)
			}
		})
	}
	if _, err := DecodeFrameChunk([]byte(`{"type":"frame.chunk","chunk_id":"` + valid.ChunkID + `"}`)); !errors.Is(err, ErrChunkInvalid) {
		t.Fatalf("DecodeFrameChunk malformed error = %v", err)
	}
	raw := append([]byte(`{"unknown":1,`), mustMarshalChunk(t, valid)[1:]...)
	if _, err := DecodeFrameChunk(raw); !errors.Is(err, ErrChunkInvalid) {
		t.Fatalf("DecodeFrameChunk unknown field error = %v", err)
	}
}

func TestChunkAssemblerRejectsDuplicateOutOfOrderAndMismatch(t *testing.T) {
	payload := testChunkPayload(t, 2*FrameChunkSize+10) // 3 chunks
	baseChunks, err := EncodeFrameChunks(payload)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("duplicate", func(t *testing.T) {
		assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
		if _, complete, err := assembler.Accept(baseChunks[0]); err != nil || complete {
			t.Fatalf("first accept = complete:%v err:%v", complete, err)
		}
		if _, _, err := assembler.Accept(baseChunks[0]); !errors.Is(err, ErrChunkDuplicate) {
			t.Fatalf("duplicate error = %v, want ErrChunkDuplicate", err)
		}
		if messages, _ := assembler.Pending(); messages != 0 {
			t.Fatalf("pending after duplicate = %d, want 0", messages)
		}
	})

	t.Run("first chunk out of order", func(t *testing.T) {
		assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
		if _, _, err := assembler.Accept(baseChunks[1]); !errors.Is(err, ErrChunkOutOfOrder) {
			t.Fatalf("error = %v, want ErrChunkOutOfOrder", err)
		}
	})

	t.Run("skipped index", func(t *testing.T) {
		assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
		if _, _, err := assembler.Accept(baseChunks[0]); err != nil {
			t.Fatal(err)
		}
		if _, _, err := assembler.Accept(baseChunks[2]); !errors.Is(err, ErrChunkOutOfOrder) {
			t.Fatalf("error = %v, want ErrChunkOutOfOrder", err)
		}
		if messages, _ := assembler.Pending(); messages != 0 {
			t.Fatalf("pending after out of order = %d, want 0", messages)
		}
	})

	t.Run("metadata mismatch", func(t *testing.T) {
		assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
		if _, _, err := assembler.Accept(baseChunks[0]); err != nil {
			t.Fatal(err)
		}
		mutated := baseChunks[1]
		mutated.SHA256 = strings.Repeat("0", 64)
		if _, _, err := assembler.Accept(mutated); !errors.Is(err, ErrChunkMetadataMismatch) {
			t.Fatalf("error = %v, want ErrChunkMetadataMismatch", err)
		}
	})

	t.Run("sha256 tampered", func(t *testing.T) {
		assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
		tampered := append([]FrameChunk(nil), baseChunks...)
		raw, err := base64.StdEncoding.DecodeString(tampered[1].Data)
		if err != nil {
			t.Fatal(err)
		}
		raw[0] ^= 0xff
		tampered[1].Data = base64.StdEncoding.EncodeToString(raw)
		for i, chunk := range tampered {
			_, complete, err := assembler.Accept(chunk)
			if i < len(tampered)-1 && err != nil {
				t.Fatalf("accept[%d]: %v", i, err)
			}
			if i == len(tampered)-1 {
				if complete || !errors.Is(err, ErrChunkHashMismatch) {
					t.Fatalf("final accept = complete:%v err:%v, want ErrChunkHashMismatch", complete, err)
				}
			}
		}
	})

	t.Run("total bytes mismatch", func(t *testing.T) {
		assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
		chunks := append([]FrameChunk(nil), baseChunks...)
		for i := range chunks {
			chunks[i].TotalBytes = len(payload) - 1
		}
		var finalErr error
		for _, chunk := range chunks {
			_, _, finalErr = assembler.Accept(chunk)
			if finalErr != nil {
				break
			}
		}
		if !errors.Is(finalErr, ErrChunkSizeMismatch) {
			t.Fatalf("error = %v, want ErrChunkSizeMismatch", finalErr)
		}
	})

	t.Run("oversized total_bytes", func(t *testing.T) {
		assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
		chunk := baseChunks[0]
		chunk.TotalBytes = MaxChunkedMessageBytes + 1
		if _, _, err := assembler.Accept(chunk); !errors.Is(err, ErrChunkTooLarge) {
			t.Fatalf("error = %v, want ErrChunkTooLarge", err)
		}
	})
}

func TestChunkAssemblerConcurrentLimitAndReset(t *testing.T) {
	assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
	firstChunks := make([]FrameChunk, 0, MaxConcurrentChunkMessages+1)
	payload := testChunkPayload(t, 2*FrameChunkSize) // 2 chunks
	for i := 0; i <= MaxConcurrentChunkMessages; i++ {
		chunks, err := EncodeFrameChunks(payload)
		if err != nil {
			t.Fatal(err)
		}
		firstChunks = append(firstChunks, chunks[0])
	}
	for i := 0; i < MaxConcurrentChunkMessages; i++ {
		if _, complete, err := assembler.Accept(firstChunks[i]); err != nil || complete {
			t.Fatalf("accept[%d] complete=%v err=%v", i, complete, err)
		}
	}
	if messages, buffered := assembler.Pending(); messages != MaxConcurrentChunkMessages || buffered <= 0 {
		t.Fatalf("pending = %d/%d, want %d positive bytes", messages, buffered, MaxConcurrentChunkMessages)
	}
	if _, _, err := assembler.Accept(firstChunks[MaxConcurrentChunkMessages]); !errors.Is(err, ErrChunkTooManyConcurrent) {
		t.Fatalf("concurrency limit error = %v, want ErrChunkTooManyConcurrent", err)
	}
	assembler.Reset()
	if messages, buffered := assembler.Pending(); messages != 0 || buffered != 0 {
		t.Fatalf("pending after Reset = %d/%d, want 0/0", messages, buffered)
	}
	if _, _, err := assembler.Accept(firstChunks[MaxConcurrentChunkMessages]); err != nil {
		t.Fatalf("accept after Reset: %v", err)
	}
}

func TestChunkAssemblerTimeoutGC(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	opts := DefaultChunkAssemblerOptions()
	opts.Now = func() time.Time { return now }
	assembler := NewChunkAssembler(opts)
	payload := testChunkPayload(t, 2*FrameChunkSize)
	chunks, err := EncodeFrameChunks(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := assembler.Accept(chunks[0]); err != nil {
		t.Fatal(err)
	}
	if messages, _ := assembler.Pending(); messages != 1 {
		t.Fatalf("pending = %d, want 1", messages)
	}
	now = now.Add(ChunkAssemblyTimeout - time.Second)
	if removed := assembler.GCExpired(); removed != 0 {
		t.Fatalf("gc before timeout removed %d, want 0", removed)
	}
	now = now.Add(time.Second) // 恰好到达 30s 超时
	if removed := assembler.GCExpired(); removed != 1 {
		t.Fatalf("gc at timeout removed %d, want 1", removed)
	}
	if messages, buffered := assembler.Pending(); messages != 0 || buffered != 0 {
		t.Fatalf("pending after timeout GC = %d/%d, want 0/0", messages, buffered)
	}

	// Accept 路径也会惰性清理过期缓冲。
	if _, _, err := assembler.Accept(chunks[0]); err != nil {
		t.Fatal(err)
	}
	now = now.Add(ChunkAssemblyTimeout + time.Second)
	otherChunks, err := EncodeFrameChunks(testChunkPayload(t, 2*FrameChunkSize))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := assembler.Accept(otherChunks[0]); err != nil {
		t.Fatal(err)
	}
	if messages, _ := assembler.Pending(); messages != 1 {
		t.Fatalf("pending after lazy GC accept = %d, want 1 (only new message)", messages)
	}
}

func TestChunkAssemblerConcurrentAssembliesRace(t *testing.T) {
	assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
	const workers = 4
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := testChunkPayload(t, 2*FrameChunkSize+128)
			chunks, err := EncodeFrameChunks(payload)
			if err != nil {
				errCh <- err
				return
			}
			var got []byte
			for _, chunk := range chunks {
				out, complete, err := assembler.Accept(chunk)
				if err != nil {
					errCh <- err
					return
				}
				if complete {
					got = out
				}
			}
			if !bytes.Equal(got, payload) {
				errCh <- errors.New("reassembled payload mismatch")
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	for {
		select {
		case <-done:
			close(errCh)
			for err := range errCh {
				t.Fatal(err)
			}
			if messages, _ := assembler.Pending(); messages != 0 {
				t.Fatalf("pending after concurrent assemblies = %d, want 0", messages)
			}
			return
		default:
			assembler.GCExpired()
			_, _ = assembler.Pending()
			time.Sleep(time.Millisecond)
		}
	}
}

func TestChunkAssemblerTotalBufferLimit(t *testing.T) {
	payload := testChunkPayload(t, FrameChunkSize+1024) // 2 chunks
	chunks, err := EncodeFrameChunks(payload)
	if err != nil {
		t.Fatal(err)
	}
	opts := DefaultChunkAssemblerOptions()
	if opts.MaxBufferedBytes != MaxBufferedChunkBytes {
		t.Fatalf("default MaxBufferedBytes = %d, want %d", opts.MaxBufferedBytes, MaxBufferedChunkBytes)
	}
	opts.MaxBufferedBytes = 300 << 10 // 仅够容纳一条 ~256KiB 消息
	assembler := NewChunkAssembler(opts)
	if _, complete, err := assembler.Accept(chunks[0]); err != nil || complete {
		t.Fatalf("first accept complete=%v err=%v", complete, err)
	}
	// 第二条未完成消息的声明总字节超过单连接总缓冲上限：拒绝且不污染计数。
	other, err := EncodeFrameChunks(testChunkPayload(t, FrameChunkSize+2048))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := assembler.Accept(other[0]); !errors.Is(err, ErrChunkBufferLimit) {
		t.Fatalf("buffer limit error = %v, want ErrChunkBufferLimit", err)
	}
	if messages, buffered := assembler.Pending(); messages != 1 || buffered == 0 {
		t.Fatalf("pending after buffer-limit rejection = %d/%d, want 1 positive", messages, buffered)
	}
	// 第一条完成后释放预留额度，后续新消息可以继续接收。
	if _, complete, err := assembler.Accept(chunks[1]); err != nil || !complete {
		t.Fatalf("finish first message complete=%v err=%v", complete, err)
	}
	if _, _, err := assembler.Accept(other[0]); err != nil {
		t.Fatalf("accept after buffer freed: %v", err)
	}
	assembler.Reset()
	if messages, buffered := assembler.Pending(); messages != 0 || buffered != 0 {
		t.Fatalf("pending after Reset = %d/%d", messages, buffered)
	}
	if _, _, err := assembler.Accept(other[0]); err != nil {
		t.Fatalf("accept after Reset: %v", err)
	}
}

func TestDecodeFrameChunkWithDataSingleDecodePath(t *testing.T) {
	payload := testChunkPayload(t, 2*FrameChunkSize+17)
	chunks, err := EncodeFrameChunks(payload)
	if err != nil {
		t.Fatal(err)
	}
	assembler := NewChunkAssembler(DefaultChunkAssemblerOptions())
	var assembled []byte
	for i, chunk := range chunks {
		raw := mustMarshalChunk(t, chunk)
		decodedChunk, decodedData, err := DecodeFrameChunkWithData(raw)
		if err != nil {
			t.Fatalf("DecodeFrameChunkWithData[%d]: %v", i, err)
		}
		wantData, err := base64.StdEncoding.DecodeString(chunk.Data)
		if err != nil || !bytes.Equal(decodedData, wantData) {
			t.Fatalf("decoded data mismatch at %d: err=%v", i, err)
		}
		out, complete, err := assembler.AcceptDecoded(decodedChunk, decodedData)
		if err != nil {
			t.Fatalf("AcceptDecoded[%d]: %v", i, err)
		}
		if complete {
			assembled = out
		}
	}
	if !bytes.Equal(assembled, payload) {
		t.Fatalf("reassembled payload mismatch")
	}
	bad := chunks[0]
	bad.Data = "***"
	if _, _, err := DecodeFrameChunkWithData(mustMarshalChunk(t, bad)); !errors.Is(err, ErrChunkInvalid) {
		t.Fatalf("bad base64 error = %v, want ErrChunkInvalid", err)
	}
	// AcceptDecoded 仍校验解码后长度上限。
	if _, _, err := assembler.AcceptDecoded(chunks[0], make([]byte, FrameChunkSize+1)); !errors.Is(err, ErrChunkInvalid) {
		t.Fatalf("oversized decoded data error = %v, want ErrChunkInvalid", err)
	}
}
