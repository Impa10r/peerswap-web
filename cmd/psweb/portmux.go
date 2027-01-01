package main

import (
	"bufio"
	"errors"
	"log"
	"net"
	"sync"
	"time"
)

// When HTTPS and plain HTTP share one port, the first byte of a connection
// tells them apart: a TLS connection opens with a handshake record (0x16),
// an HTTP request with a method name such as GET.
const tlsHandshakeRecord = 0x16

// how long a new connection may take to send its first byte
const portMuxPeekTimeout = 10 * time.Second

// peekedConn is a connection whose first bytes were already read into r
type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// queueListener is a net.Listener fed with connections by the port mux
type queueListener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newQueueListener(addr net.Addr) *queueListener {
	return &queueListener{
		addr:   addr,
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *queueListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *queueListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *queueListener) Addr() net.Addr {
	return l.addr
}

// deliver hands c to the listener, or closes it if the listener is closed
func (l *queueListener) deliver(c net.Conn) {
	select {
	case l.conns <- c:
	case <-l.closed:
		c.Close()
	}
}

// listenSharedPort listens on addr and splits the connections between a TLS
// listener and a plain one. The TLS listener yields raw connections: the
// HTTPS server does the handshake.
func listenSharedPort(addr string) (tlsL, plainL *queueListener, err error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}

	tlsL = newQueueListener(l.Addr())
	plainL = newQueueListener(l.Addr())

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				log.Println("Accept:", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
			go dispatchConn(c, tlsL, plainL)
		}
	}()

	return tlsL, plainL, nil
}

func dispatchConn(c net.Conn, tlsL, plainL *queueListener) {
	c.SetReadDeadline(time.Now().Add(portMuxPeekTimeout))
	r := bufio.NewReader(c)
	first, err := r.Peek(1)
	c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return
	}

	pc := &peekedConn{Conn: c, r: r}
	if first[0] == tlsHandshakeRecord {
		tlsL.deliver(pc)
	} else {
		plainL.deliver(pc)
	}
}
