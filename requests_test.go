package kmip

import (
	"context"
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
