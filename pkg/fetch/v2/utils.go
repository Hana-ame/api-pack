package fetch

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

var gzipReaderPool sync.Pool

type pooledGzipReader struct {
	*gzip.Reader
	closed bool
}

func (p *pooledGzipReader) Close() error {
	if p.closed {
		return nil
	}
	p.closed = true
	err := p.Reader.Close()
	gzipReaderPool.Put(p.Reader)
	p.Reader = nil
	return err
}

type zstdReadCloser struct {
	*zstd.Decoder
	closed bool
}

func (z *zstdReadCloser) Close() error {
	if z.closed {
		return nil
	}
	z.closed = true
	z.Decoder.Close()
	return nil
}

// ResponseToReadCloser 根据 Content-Encoding 返回解压后的 ReadCloser。
// 调用方务必在读取完成后调用 Close() 以归还 gzip.Reader 池对象并释放 zstd 解码器缓冲。
func ResponseToReadCloser(r *http.Response) (io.ReadCloser, error) {
	switch r.Header.Get("Content-Encoding") {
	case "gzip":
		if pooled := gzipReaderPool.Get(); pooled != nil {
			gr := pooled.(*gzip.Reader)
			if err := gr.Reset(r.Body); err != nil {
				return nil, err
			}
			return &pooledGzipReader{Reader: gr}, nil
		}
		gr, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		return &pooledGzipReader{Reader: gr}, nil
	case "br":
		br := brotli.NewReader(r.Body)
		if br == nil {
			return nil, fmt.Errorf("header is br and failed to make new reader")
		}
		return io.NopCloser(br), nil
	case "zstd":
		// WithDecoderConcurrency(1) 避免每次 NewReader 额外拉起后台解压 goroutine
		dec, err := zstd.NewReader(r.Body, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		return &zstdReadCloser{Decoder: dec}, nil
	default:
		return io.NopCloser(r.Body), nil
	}
}

// ResponseToReader 保留向后兼容签名，内部委托给 ResponseToReadCloser。
func ResponseToReader(r *http.Response) (reader io.Reader, err error) {
	return ResponseToReadCloser(r)
}
