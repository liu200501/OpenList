package stream_test

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

// TestMultiReaderAtForceRangeIsBounded guards the archive-in-crypt cold-start
// regression: zip's single-volume path uses NewMultiReaderAt, whose offset-0
// reader must not be the unbounded sequential SeekableStream (that produced
// Range{Length:-1} and made the plaintext cache pull the whole archive).
// Passing forceRange=true must make even offset-0 reads issue finite ranges.
func TestMultiReaderAtForceRangeIsBounded(t *testing.T) {
	data := randomData(4 * 1024 * 1024)
	var gets, badRange atomic.Int64

	rr := stream.RangeReaderFunc(func(ctx context.Context, r http_range.Range) (io.ReadCloser, error) {
		gets.Add(1)
		if r.Length < 0 || r.Start < 0 || r.Start > int64(len(data)) || r.Start+r.Length > int64(len(data)) {
			badRange.Add(1)
			if r.Length < 0 {
				r.Length = int64(len(data)) - r.Start
			}
		}
		return io.NopCloser(io.NewSectionReader(bytes.NewReader(data), r.Start, r.Length)), nil
	})
	ss, err := stream.NewSeekableStream(&stream.FileStream{
		Obj: &model.Object{Size: int64(len(data))},
		Ctx: context.Background(),
	}, &model.Link{RangeReader: rr, ContentLength: int64(len(data))})
	if err != nil {
		t.Fatalf("NewSeekableStream() error = %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	mra, err := stream.NewMultiReaderAt([]*stream.SeekableStream{ss}, true)
	if err != nil {
		t.Fatalf("NewMultiReaderAt(forceRange) error = %v", err)
	}

	// Read from offset 0 and several far-apart offsets; none may be unbounded.
	buf := make([]byte, 4096)
	for _, off := range []int64{0, 1024 * 1024, 3 * 1024 * 1024} {
		readAtFull(t, mra, data, off, buf)
	}
	if gets.Load() == 0 {
		t.Fatal("no range requests were issued")
	}
	if bad := badRange.Load(); bad != 0 {
		t.Fatalf("%d range requests were unbounded or out of file bounds", bad)
	}
}
