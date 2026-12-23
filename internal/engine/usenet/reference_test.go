package usenet

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
)

// This file freezes the article read path as it was before the fast
// decoder: a per-byte line limit under textproto's 4 KiB reader, its
// DotReader, io.ReadAll and DecodeYEnc. It is the reference every fast path
// is compared with, and the "before" side of the benchmarks.

// refLineLimitConn is the original lineLimitConn.
type refLineLimitConn struct {
	net.Conn

	run int
}

func (c *refLineLimitConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)

	for _, b := range p[:n] {
		if b == '\n' {
			c.run = 0
			continue
		}

		c.run++
		if c.run > maxLineBytes {
			return 0, errLineTooLong
		}
	}

	return n, err
}

// refConn is the original connection: only what BODY needs.
type refConn struct {
	tp *textproto.Conn
}

func newRefConn(nc net.Conn) *refConn {
	return &refConn{tp: textproto.NewConn(&refLineLimitConn{Conn: nc})}
}

// status reads a response line the way conn.cmd did.
func (c *refConn) status() (int, string, error) {
	code, msg, err := c.tp.ReadCodeLine(0)

	var protoErr *textproto.Error
	if errors.As(err, &protoErr) {
		return protoErr.Code, protoErr.Msg, nil
	}

	return code, msg, err
}

// body is the original conn.body after the command was sent.
func (c *refConn) body() ([]byte, error) {
	code, msg, err := c.status()
	if err != nil {
		return nil, err
	}

	switch code {
	case 222:
	case 430, 423:
		return nil, ErrArticleNotFound
	case 480, 481:
		return nil, ErrAuth
	default:
		return nil, fmt.Errorf("nntp BODY: %d %s", code, msg)
	}

	return refReadBody(c.tp)
}

// refReadBody is the original body read: dot-unstuffed and size-capped.
func refReadBody(tp *textproto.Conn) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(tp.DotReader(), maxArticleBytes+1))
	if err != nil {
		return nil, err
	}

	if len(data) > maxArticleBytes {
		return nil, errors.New("nntp: article too large")
	}

	return data, nil
}

// article is the original fetch of one article: conn.body then the decode
// download.write did, with its error wrapping.
func (c *refConn) article() (*Part, error) {
	body, err := c.body()
	if err != nil {
		return nil, err
	}

	part, err := DecodeYEnc(bytesReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errDamaged, err)
	}

	return part, nil
}
