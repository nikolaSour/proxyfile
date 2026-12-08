package main

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"
)

type socksError byte

func (s socksError) Error() string { return "SOCKS request rejected" }

func writeAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := writer.Write(data)
		data = data[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

func authenticate(ctx context.Context, server upstream) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", server.endpoint())
	if err != nil {
		return nil, errors.New("upstream TCP connection failed")
	}
	stopClose := context.AfterFunc(ctx, func() { conn.Close() })
	succeeded := false
	defer func() {
		stopClose()
		if !succeeded {
			conn.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if err = writeAll(conn, []byte{5, 1, 2}); err != nil {
		return nil, err
	}
	var reply [2]byte
	if _, err = io.ReadFull(conn, reply[:]); err != nil || reply != [2]byte{5, 2} {
		return nil, errors.New("upstream authentication method rejected or timed out")
	}
	credentials := make([]byte, 0, 3+len(server.User)+len(server.Password))
	credentials = append(credentials, 1, byte(len(server.User)))
	credentials = append(credentials, server.User...)
	credentials = append(credentials, byte(len(server.Password)))
	credentials = append(credentials, server.Password...)
	if err = writeAll(conn, credentials); err != nil {
		return nil, err
	}
	if _, err = io.ReadFull(conn, reply[:]); err != nil || reply != [2]byte{1, 0} {
		return nil, errors.New("upstream authentication rejected or timed out")
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	succeeded = true
	return conn, nil
}

// 原样保留地址类型与域名字节，让上游解析域名，不在入口自行解析目标。
func readAddress(reader io.Reader, kind byte) ([]byte, error) {
	address := []byte{kind}
	length := 0
	switch kind {
	case 1:
		length = net.IPv4len
	case 4:
		length = net.IPv6len
	case 3:
		var size [1]byte
		if _, err := io.ReadFull(reader, size[:]); err != nil {
			return nil, err
		}
		if size[0] == 0 {
			return nil, socksError(8)
		}
		address = append(address, size[0])
		length = int(size[0])
	default:
		return nil, socksError(8)
	}
	start := len(address)
	address = append(address, make([]byte, length+2)...)
	_, err := io.ReadFull(reader, address[start:])
	return address, err
}

func readRequest(conn net.Conn) ([]byte, error) {
	if err := conn.SetDeadline(time.Now().Add(HandshakeTimeout)); err != nil {
		return nil, err
	}
	var hello [2]byte
	if _, err := io.ReadFull(conn, hello[:]); err != nil || hello[0] != 5 {
		return nil, errors.New("invalid local SOCKS greeting")
	}
	methods := make([]byte, int(hello[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return nil, err
	}
	noAuth := false
	for _, method := range methods {
		noAuth = noAuth || method == 0
	}
	if !noAuth {
		_ = writeAll(conn, []byte{5, 255})
		return nil, errors.New("local client must offer no-authentication method")
	}
	if err := writeAll(conn, []byte{5, 0}); err != nil {
		return nil, err
	}
	var command [4]byte
	if _, err := io.ReadFull(conn, command[:]); err != nil {
		return nil, err
	}
	if command[0] != 5 || command[2] != 0 {
		return nil, socksError(1)
	}
	if command[1] != 1 {
		return nil, socksError(7) // 只接受 TCP CONNECT；不处理 BIND 或 UDP ASSOCIATE。
	}
	address, err := readAddress(conn, command[3])
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	return address, err
}

func sendReply(conn net.Conn, code byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(HandshakeTimeout)); err != nil {
		return err
	}
	err := writeAll(conn, []byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	return err
}

func connectDestination(ctx context.Context, conn net.Conn, address []byte) error {
	stopClose := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopClose()
	if err := conn.SetDeadline(time.Now().Add(HandshakeTimeout)); err != nil {
		return err
	}
	if err := writeAll(conn, append([]byte{5, 1, 0}, address...)); err != nil {
		return err
	}
	var reply [4]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return err
	}
	if reply[0] != 5 || reply[2] != 0 {
		return errors.New("invalid upstream CONNECT reply")
	}
	if reply[1] != 0 {
		if reply[1] <= 8 {
			return socksError(reply[1])
		}
		return socksError(1)
	}
	if _, err := readAddress(conn, reply[3]); err != nil {
		return err
	}
	return conn.SetDeadline(time.Time{})
}

var relayBuffers = make(chan []byte, BufferCacheSlots)

func takeBuffer() []byte {
	select {
	case buffer := <-relayBuffers:
		return buffer
	default:
		return make([]byte, RelayBufferSize)
	}
}

func returnBuffer(buffer []byte) {
	select {
	case relayBuffers <- buffer:
	default: // 超出缓存上限后释放引用，交给 GC 回收。
	}
}

type countingWriter struct {
	writer io.Writer
	bytes  *atomic.Uint64
}

func (w countingWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	w.bytes.Add(uint64(n))
	return n, err
}

type readerOnly struct{ io.Reader }

func copyDirection(dst, src net.Conn, counter *atomic.Uint64) error {
	buffer := takeBuffer()
	defer returnBuffer(buffer)
	// 包装 Reader/Writer，确保使用指定大小的缓冲，且统计实际写出的字节。
	_, err := io.CopyBuffer(countingWriter{dst, counter}, readerOnly{src}, buffer)
	if err == nil {
		if halfCloser, ok := dst.(interface{ CloseWrite() error }); ok {
			err = halfCloser.CloseWrite()
		}
	}
	if err != nil {
		// 任一方向异常时，关闭两端，唤醒另一方向阻塞的读写。
		src.Close()
		dst.Close()
	}
	return err
}

func relay(local, remote net.Conn, upBytes, downBytes *atomic.Uint64) error {
	down := make(chan error, 1)
	go func() { down <- copyDirection(local, remote, downBytes) }()
	upErr := copyDirection(remote, local, upBytes)
	downErr := <-down
	if upErr != nil {
		return upErr
	}
	return downErr
}
