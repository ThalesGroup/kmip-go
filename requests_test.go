package kmip

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"

	"github.com/gemalto/kmip-go/kmip14"
	"github.com/gemalto/kmip-go/ttlv"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestServer(t *testing.T, srv *Server) (string, <-chan error) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ln)
	}()

	t.Cleanup(func() {
		_ = srv.Close()
	})

	return ln.Addr().String(), serveErr
}

func newDiscoverVersionsHandler() *StandardProtocolHandler {
	mux := &OperationMux{}
	mux.Handle(kmip14.OperationDiscoverVersions, &DiscoverVersionsHandler{
		SupportedVersions: []ProtocolVersion{
			{ProtocolVersionMajor: 1, ProtocolVersionMinor: 4},
			{ProtocolVersionMajor: 1, ProtocolVersionMinor: 2},
		},
	})

	return &StandardProtocolHandler{
		MessageHandler: mux,
		ProtocolVersion: ProtocolVersion{
			ProtocolVersionMajor: 1,
			ProtocolVersionMinor: 4,
		},
	}
}

func marshalDiscoverVersionsRequest(t *testing.T) []byte {
	t.Helper()

	biID := uuid.New()
	msg := RequestMessage{
		RequestHeader: RequestHeader{
			ProtocolVersion: ProtocolVersion{
				ProtocolVersionMajor: 1,
				ProtocolVersionMinor: 4,
			},
			BatchCount: 1,
		},
		BatchItem: []RequestBatchItem{
			{
				UniqueBatchItemID: biID[:],
				Operation:         kmip14.OperationDiscoverVersions,
				RequestPayload:    DiscoverVersionsRequestPayload{},
			},
		},
	}

	req, err := ttlv.Marshal(msg)
	require.NoError(t, err)

	return req
}

func readAndAssertDiscoverVersionsResponse(t *testing.T, conn net.Conn) {
	t.Helper()

	dec := ttlv.NewDecoder(conn)
	respTTLV, err := dec.NextTTLV()
	require.NoError(t, err)

	var respMsg ResponseMessage
	err = dec.DecodeValue(&respMsg, respTTLV)
	require.NoError(t, err)
	require.Len(t, respMsg.BatchItem, 1)
	assert.Equal(t, kmip14.ResultStatusSuccess, respMsg.BatchItem[0].ResultStatus)
}

func TestServer_DiscoverVersions(t *testing.T) {
	srv := &Server{
		Handler: newDiscoverVersionsHandler(),
	}
	addr, serveErr := newTestServer(t, srv)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)

	reqBytes := marshalDiscoverVersionsRequest(t)

	// Send two sequential requests over the same connection.
	for i := 0; i < 2; i++ {
		_, err = conn.Write(reqBytes)
		require.NoError(t, err)
		readAndAssertDiscoverVersionsResponse(t, conn)
	}

	require.NoError(t, conn.Close())

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(ctx))
	require.ErrorIs(t, <-serveErr, ErrServerClosed)
}

func TestServer_RejectsOversizedMessage(t *testing.T) {
	srv := &Server{
		Handler: newDiscoverVersionsHandler(),
	}
	addr, _ := newTestServer(t, srv)

	// PoC-style RequestMessage header declaring 12 MiB (0x00C00000) without body.
	badConn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer badConn.Close()

	_, err = badConn.Write(ttlv.Hex2bytes("42 00 78 01 00 C0 00 00"))
	require.NoError(t, err)

	require.NoError(t, badConn.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 1)
	_, err = badConn.Read(buf)
	require.ErrorIs(t, err, io.EOF)

	// Server must remain healthy and serve subsequent valid connections.
	goodConn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer goodConn.Close()

	_, err = goodConn.Write(marshalDiscoverVersionsRequest(t))
	require.NoError(t, err)
	readAndAssertDiscoverVersionsResponse(t, goodConn)
}

func TestServer_ReadTimeoutOnIncompleteMessage(t *testing.T) {
	srv := &Server{
		Handler:     newDiscoverVersionsHandler(),
		ReadTimeout: 60 * time.Millisecond,
	}
	addr, _ := newTestServer(t, srv)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer conn.Close()

	// Send an 8-byte RequestMessage header declaring 64 bytes, then stall.
	_, err = conn.Write(ttlv.Hex2bytes("42 00 78 01 00 00 00 40"))
	require.NoError(t, err)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 1)
	_, err = conn.Read(buf)
	require.ErrorIs(t, err, io.EOF)
}

func TestServer_IdleTimeout(t *testing.T) {
	srv := &Server{
		Handler:     newDiscoverVersionsHandler(),
		IdleTimeout: 60 * time.Millisecond,
	}
	addr, _ := newTestServer(t, srv)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 1)
	_, err = conn.Read(buf)
	require.ErrorIs(t, err, io.EOF)
}

func TestServer_MaxConnsAndClose(t *testing.T) {
	srv := &Server{
		Handler:  newDiscoverVersionsHandler(),
		MaxConns: 2,
	}
	addr, serveErr := newTestServer(t, srv)
	reqBytes := marshalDiscoverVersionsRequest(t)

	c1, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer c1.Close()
	_, err = c1.Write(reqBytes)
	require.NoError(t, err)
	readAndAssertDiscoverVersionsResponse(t, c1)

	c2, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer c2.Close()
	_, err = c2.Write(reqBytes)
	require.NoError(t, err)
	readAndAssertDiscoverVersionsResponse(t, c2)

	// Third connection should wait behind MaxConns=2 until c1 closes.
	c3, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer c3.Close()
	_, err = c3.Write(reqBytes)
	require.NoError(t, err)

	require.NoError(t, c3.SetReadDeadline(time.Now().Add(60*time.Millisecond)))
	var peekBuf [1]byte
	_, err = c3.Read(peekBuf[:])
	var ne net.Error
	require.ErrorAs(t, err, &ne)
	assert.True(t, ne.Timeout())

	// Closing c1 frees a slot so c3 is accepted and served.
	require.NoError(t, c1.Close())
	require.NoError(t, c3.SetReadDeadline(time.Now().Add(time.Second)))
	readAndAssertDiscoverVersionsResponse(t, c3)

	// srv.Close() terminates active connections and causes Serve to return ErrServerClosed.
	require.NoError(t, srv.Close())
	require.ErrorIs(t, <-serveErr, ErrServerClosed)

	require.NoError(t, c2.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = c2.Read(peekBuf[:])
	require.Error(t, err)
}

func TestServer_FirstByteReadHeaderTimeout(t *testing.T) {
	srv := &Server{
		Handler:           newDiscoverVersionsHandler(),
		ReadHeaderTimeout: 60 * time.Millisecond,
		IdleTimeout:       -1,
	}
	addr, _ := newTestServer(t, srv)

	// Connect and send 0 bytes; newly accepted connection must time out under ReadHeaderTimeout.
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	var buf [1]byte
	_, err = conn.Read(buf[:])
	require.ErrorIs(t, err, io.EOF)
}

func TestServer_SharedMaxConnsAcrossListeners(t *testing.T) {
	srv := &Server{
		Handler:  newDiscoverVersionsHandler(),
		MaxConns: 2,
	}

	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() { _ = srv.Serve(ln1) }()
	go func() { _ = srv.Serve(ln2) }()
	t.Cleanup(func() { _ = srv.Close() })

	reqBytes := marshalDiscoverVersionsRequest(t)

	c1, err := net.DialTimeout("tcp", ln1.Addr().String(), time.Second)
	require.NoError(t, err)
	defer c1.Close()
	_, err = c1.Write(reqBytes)
	require.NoError(t, err)
	readAndAssertDiscoverVersionsResponse(t, c1)

	c2, err := net.DialTimeout("tcp", ln2.Addr().String(), time.Second)
	require.NoError(t, err)
	defer c2.Close()
	_, err = c2.Write(reqBytes)
	require.NoError(t, err)
	readAndAssertDiscoverVersionsResponse(t, c2)

	// 3rd connection on ln2 must be blocked by shared MaxConns=2 until c1 on ln1 closes.
	c3, err := net.DialTimeout("tcp", ln2.Addr().String(), time.Second)
	require.NoError(t, err)
	defer c3.Close()
	_, err = c3.Write(reqBytes)
	require.NoError(t, err)

	require.NoError(t, c3.SetReadDeadline(time.Now().Add(60*time.Millisecond)))
	var peekBuf [1]byte
	_, err = c3.Read(peekBuf[:])
	var ne net.Error
	require.ErrorAs(t, err, &ne)
	assert.True(t, ne.Timeout())

	require.NoError(t, c1.Close())
	require.NoError(t, c3.SetReadDeadline(time.Now().Add(time.Second)))
	readAndAssertDiscoverVersionsResponse(t, c3)
}

func TestServer_ShutdownWithIdleAndActiveConnections(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	mux := &OperationMux{}
	mux.Handle(kmip14.OperationDiscoverVersions, ItemHandlerFunc(func(_ context.Context, _ *Request) (*ResponseBatchItem, error) {
		close(entered)
		<-release
		return &ResponseBatchItem{
			ResultStatus: kmip14.ResultStatusSuccess,
		}, nil
	}))

	srv := &Server{
		Handler: &StandardProtocolHandler{
			MessageHandler: mux,
			ProtocolVersion: ProtocolVersion{
				ProtocolVersionMajor: 1,
				ProtocolVersionMinor: 4,
			},
		},
	}
	addr, serveErr := newTestServer(t, srv)

	// Open an idle connection (waits in Peek(1)).
	idleConn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer idleConn.Close()

	// Open an active connection whose handler blocks until released.
	activeConn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer activeConn.Close()
	_, err = activeConn.Write(marshalDiscoverVersionsRequest(t))
	require.NoError(t, err)

	<-entered

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutdownDone <- srv.Shutdown(ctx)
	}()

	// Idle connection should be closed promptly while active connection is still in flight.
	require.NoError(t, idleConn.SetReadDeadline(time.Now().Add(time.Second)))
	var buf [1]byte
	_, err = idleConn.Read(buf[:])
	require.ErrorIs(t, err, io.EOF)

	// Release active handler and verify response succeeds before Shutdown finishes.
	close(release)
	readAndAssertDiscoverVersionsResponse(t, activeConn)

	require.NoError(t, <-shutdownDone)
	require.ErrorIs(t, <-serveErr, ErrServerClosed)
}

func TestServer_ErrorResponsesEncoded(t *testing.T) {
	srv := &Server{
		Handler: newDiscoverVersionsHandler(), // LogTraffic: false
	}
	addr, _ := newTestServer(t, srv)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer conn.Close()

	// 1. Valid TTLV with wrong top-level tag triggers parseMessage error.
	badTagMsg, err := ttlv.Marshal(ttlv.Value{Tag: kmip14.TagComment, Value: "not a request"})
	require.NoError(t, err)
	_, err = conn.Write(badTagMsg)
	require.NoError(t, err)

	dec := ttlv.NewDecoder(conn)
	respTTLV, err := dec.NextTTLV()
	require.NoError(t, err)

	var respMsg ResponseMessage
	require.NoError(t, dec.DecodeValue(&respMsg, respTTLV))
	assert.Equal(t, 1, respMsg.ResponseHeader.BatchCount)
	require.Len(t, respMsg.BatchItem, 1)
	assert.Equal(t, kmip14.ResultStatusOperationFailed, respMsg.BatchItem[0].ResultStatus)
	assert.Equal(t, kmip14.ResultReasonInvalidMessage, respMsg.BatchItem[0].ResultReason)

	// 2. MaximumResponseSize too small triggers ResponseTooLarge error response.
	biID := uuid.New()
	smallMaxReq, err := ttlv.Marshal(RequestMessage{
		RequestHeader: RequestHeader{
			ProtocolVersion: ProtocolVersion{
				ProtocolVersionMajor: 1,
				ProtocolVersionMinor: 4,
			},
			MaximumResponseSize: 16,
			BatchCount:          1,
		},
		BatchItem: []RequestBatchItem{
			{
				UniqueBatchItemID: biID[:],
				Operation:         kmip14.OperationDiscoverVersions,
				RequestPayload:    DiscoverVersionsRequestPayload{},
			},
		},
	})
	require.NoError(t, err)
	_, err = conn.Write(smallMaxReq)
	require.NoError(t, err)

	respTTLV, err = dec.NextTTLV()
	require.NoError(t, err)
	respMsg = ResponseMessage{}
	require.NoError(t, dec.DecodeValue(&respMsg, respTTLV))
	assert.Equal(t, 1, respMsg.ResponseHeader.BatchCount)
	require.Len(t, respMsg.BatchItem, 1)
	assert.Equal(t, kmip14.ResultStatusOperationFailed, respMsg.BatchItem[0].ResultStatus)
	assert.Equal(t, kmip14.ResultReasonResponseTooLarge, respMsg.BatchItem[0].ResultReason)
}

func TestServer_TLSHandshakeTimeout(t *testing.T) {
	cert, err := tls.LoadX509KeyPair("./pykmip-server/server.cert", "./pykmip-server/server.key")
	require.NoError(t, err)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{cert},
	})

	srv := &Server{
		Handler:           newDiscoverVersionsHandler(),
		ReadHeaderTimeout: 60 * time.Millisecond,
	}
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() { _ = srv.Close() })

	// Plain TCP client that stalls during TLS handshake.
	conn, err := net.DialTimeout("tcp", rawLn.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	var buf [1]byte
	_, err = conn.Read(buf[:])
	require.ErrorIs(t, err, io.EOF)
}
