package modelapi

import (
	"bytes"
	"errors"
	"io"
	"os"
)

const imageResponseMemoryLimit = 1 << 20

type imageJSONWriter interface {
	io.Writer
	WriteString(string) (int, error)
	WriteByte(byte) error
}

// imageResponsePayload 将较大的图片 JSON 响应暂存到临时文件，避免并发请求
// 同时把完整 Base64 响应长期留在 Go 堆中。
type imageResponsePayload struct {
	buffer bytes.Buffer
	file   *os.File
	path   string
	size   int64
	err    error
}

func imageResponsePayloadFromBytes(data []byte) (*imageResponsePayload, error) {
	payload := &imageResponsePayload{}
	if _, err := payload.Write(data); err != nil {
		_ = payload.Close()
		return nil, err
	}
	return payload, nil
}

func (p *imageResponsePayload) Write(data []byte) (int, error) {
	if p.err != nil {
		return 0, p.err
	}
	if p.file == nil && int64(p.buffer.Len()+len(data)) <= imageResponseMemoryLimit {
		written, err := p.buffer.Write(data)
		p.size += int64(written)
		if err == nil && written != len(data) {
			err = io.ErrShortWrite
		}
		if err != nil {
			p.err = err
		}
		return written, err
	}
	if err := p.spill(); err != nil {
		p.err = err
		return 0, err
	}
	written, err := p.file.Write(data)
	p.size += int64(written)
	if err == nil && written != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		p.err = err
	}
	return written, err
}

func (p *imageResponsePayload) WriteString(value string) (int, error) {
	if p.err != nil {
		return 0, p.err
	}
	if p.file == nil && int64(p.buffer.Len()+len(value)) <= imageResponseMemoryLimit {
		written, err := p.buffer.WriteString(value)
		p.size += int64(written)
		if err == nil && written != len(value) {
			err = io.ErrShortWrite
		}
		if err != nil {
			p.err = err
		}
		return written, err
	}
	if err := p.spill(); err != nil {
		p.err = err
		return 0, err
	}
	written, err := io.WriteString(p.file, value)
	p.size += int64(written)
	if err == nil && written != len(value) {
		err = io.ErrShortWrite
	}
	if err != nil {
		p.err = err
	}
	return written, err
}

func (p *imageResponsePayload) WriteByte(value byte) error {
	if p.err != nil {
		return p.err
	}
	if p.file == nil && p.buffer.Len() < imageResponseMemoryLimit {
		err := p.buffer.WriteByte(value)
		if err == nil {
			p.size++
		} else {
			p.err = err
		}
		return err
	}
	if err := p.spill(); err != nil {
		p.err = err
		return err
	}
	buffer := [1]byte{value}
	written, err := p.file.Write(buffer[:])
	p.size += int64(written)
	if err != nil {
		p.err = err
	} else if written != len(buffer) {
		p.err = io.ErrShortWrite
		return p.err
	}
	return err
}

func (p *imageResponsePayload) spill() error {
	if p.file != nil {
		return nil
	}
	file, err := os.CreateTemp("", "chatgpt2api-image-response-*.json")
	if err != nil {
		return err
	}
	p.file = file
	p.path = file.Name()
	if p.buffer.Len() > 0 {
		written, err := file.Write(p.buffer.Bytes())
		if err != nil || written != p.buffer.Len() {
			_ = p.Close()
			if err == nil {
				err = io.ErrShortWrite
			}
			return err
		}
	}
	p.buffer = bytes.Buffer{}
	return nil
}

func (p *imageResponsePayload) Err() error {
	return p.err
}

func (p *imageResponsePayload) Size() int64 {
	return p.size
}

func (p *imageResponsePayload) Reader() (io.Reader, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.file == nil {
		return bytes.NewReader(p.buffer.Bytes()), nil
	}
	if _, err := p.file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return p.file, nil
}

func (p *imageResponsePayload) Bytes() ([]byte, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.file == nil {
		return p.buffer.Bytes(), nil
	}
	if _, err := p.file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(p.file)
}

func (p *imageResponsePayload) WriteTo(writer io.Writer) error {
	if p.err != nil {
		return p.err
	}
	if p.file == nil {
		written, err := writer.Write(p.buffer.Bytes())
		if err != nil {
			return err
		}
		if written != p.buffer.Len() {
			return io.ErrShortWrite
		}
		return nil
	}
	if _, err := p.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	written, err := io.Copy(writer, p.file)
	if err != nil {
		return err
	}
	if written != p.size {
		return io.ErrShortWrite
	}
	return nil
}

func (p *imageResponsePayload) Close() error {
	var closeErr error
	if p.file != nil {
		closeErr = p.file.Close()
		p.file = nil
	}
	if p.path != "" {
		if err := os.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) && closeErr == nil {
			closeErr = err
		}
		p.path = ""
	}
	p.buffer = bytes.Buffer{}
	return closeErr
}
