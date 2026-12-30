package rtsp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type logCall struct {
	level   string
	message string
	context any
}

type testLogger struct {
	mu    sync.Mutex
	calls []logCall
}

func (l *testLogger) Info(message string, context any)  { l.append("info", message, context) }
func (l *testLogger) Warn(message string, context any)  { l.append("warn", message, context) }
func (l *testLogger) Error(message string, context any) { l.append("error", message, context) }

func (l *testLogger) append(level, message string, context any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, logCall{level: level, message: message, context: context})
}

func (l *testLogger) has(level, message string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, call := range l.calls {
		if call.level == level && call.message == message {
			return true
		}
	}
	return false
}

func (l *testLogger) find(level, message string) (logCall, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, call := range l.calls {
		if call.level == level && call.message == message {
			return call, true
		}
	}
	return logCall{}, false
}

func TestResolveControlURLPreservesAggregateQuery(t *testing.T) {
	base := mustParseURL(t, "rtsp://127.0.0.1:554/stream?freq=354&x_pmt=44")

	resolved := resolveControlURL("track1", base)

	if got, want := resolved.String(), "rtsp://127.0.0.1:554/track1?freq=354&x_pmt=44"; got != want {
		t.Fatalf("resolveControlURL() = %q, want %q", got, want)
	}
}

func TestParseSdpTrackSkipsShortMediaLine(t *testing.T) {
	streamURL := mustParseURL(t, "rtsp://127.0.0.1:554/stream")
	body := strings.Join([]string{
		"v=0",
		"m=video",
		"a=control:track0",
		"m=video 0 RTP/AVP 33",
		"a=control:track1",
	}, "\r\n")

	track, err := parseSdpTrack(body, streamURL)
	if err != nil {
		t.Fatalf("parseSdpTrack() error = %v", err)
	}
	if got, want := track.setupURL.String(), "rtsp://127.0.0.1:554/track1"; got != want {
		t.Fatalf("setupURL = %q, want %q", got, want)
	}
	if got, want := track.playURL.String(), "rtsp://127.0.0.1:554/track1"; got != want {
		t.Fatalf("playURL = %q, want %q", got, want)
	}
}

func TestUdpRtpReorderBufferReordersBurst(t *testing.T) {
	var sequences []uint16
	buffer := newUdpRtpReorderBuffer(func(packet []byte) {
		sequences = append(sequences, uint16(packet[2])<<8|uint16(packet[3]))
	})

	buffer.push(buildRtpPacket(buildTsPacket(0x11), 1))
	buffer.push(buildRtpPacket(buildTsPacket(0x22), 3))
	buffer.push(buildRtpPacket(buildTsPacket(0x33), 2))
	buffer.flushRemaining()

	if got, want := fmt.Sprint(sequences), "[1 2 3]"; got != want {
		t.Fatalf("unexpected sequence order: got %s want %s", got, want)
	}
}

func TestRelayFallsBackToUdpAndStreamsMpegTS(t *testing.T) {
	tcpPort := reserveTCPPort(t)
	serverRtpPort := reserveUDPPort(t)
	serverRtcpPort := reserveUDPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream?freq=354&msys=dvbc&pids=0,16,17,18&x_pmt=44", tcpPort)
	tsPayload := buildTsPacket(0x22)

	logger := &testLogger{}
	var mu sync.Mutex
	requests := make([]string, 0, 8)
	targets := make([]string, 0, 8)
	headers := make([]map[string]string, 0, 8)
	var udpClientPort int

	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	sendDone := make(chan struct{})
	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		mu.Lock()
		requests = append(requests, method)
		targets = append(targets, target)
		headers = append(headers, requestHeaders)
		mu.Unlock()

		cseq := requestHeaders["cseq"]
		if cseq == "" {
			cseq = "1"
		}

		switch method {
		case "DESCRIBE":
			sdp := strings.Join([]string{
				"v=0",
				"o=- 0 0 IN IP4 127.0.0.1",
				"s=octopus",
				"t=0 0",
				"a=control:*",
				"m=video 0 RTP/AVP 33",
				"c=IN IP4 0.0.0.0",
				"a=control:track1",
			}, "\r\n")
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Content-Type: application/sdp",
				fmt.Sprintf("Content-Length: %d", len(sdp)),
				"",
				sdp,
			}, "\r\n"))
		case "SETUP":
			transport := requestHeaders["transport"]
			switch {
			case strings.Contains(transport, "RTP/AVP/TCP"):
				writeResponse(strings.Join([]string{
					"RTSP/1.0 461 Unsupported Transport",
					"CSeq: " + cseq,
					"",
					"",
				}, "\r\n"))
			case strings.Contains(transport, "RTP/AVP;unicast;client_port="):
				udpClientPort = parseClientPort(t, transport)
				writeResponse(strings.Join([]string{
					"RTSP/1.0 200 OK",
					"CSeq: " + cseq,
					"Session: 12345678",
					fmt.Sprintf("Transport: RTP/AVP;unicast;client_port=%d-%d;server_port=%d-%d", udpClientPort, udpClientPort+1, serverRtpPort, serverRtcpPort),
					"",
					"",
				}, "\r\n"))
			default:
				t.Fatalf("unexpected transport header: %q", transport)
			}
		case "PLAY":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
			udpConn := mustDialUDP(t, udpClientPort)
			defer udpConn.Close()
			_, _ = udpConn.Write(buildRtpPacket(tsPayload, 1))
			close(sendDone)
		case "TEARDOWN":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
		default:
			t.Fatalf("unexpected RTSP method %q", method)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	recorder := httptest.NewRecorder()
	err := Relay(ctx, recorder, aggregateURL, logger)
	if err != nil {
		t.Fatalf("Relay() error = %v", err)
	}

	if got, want := recorder.Code, 200; got != want {
		t.Fatalf("status code = %d, want %d", got, want)
	}
	if got := recorder.Header().Get("Content-Type"); !strings.Contains(got, "video/mp2t") {
		t.Fatalf("content-type = %q, want video/mp2t", got)
	}
	if got := recorder.Body.String(); got != string(tsPayload) {
		t.Fatalf("unexpected body, got %d bytes", len(got))
	}

	<-sendDone

	mu.Lock()
	defer mu.Unlock()
	if got, want := requests, []string{"DESCRIBE", "SETUP", "SETUP", "SETUP", "PLAY", "TEARDOWN"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("unexpected request sequence: got %v want %v", got, want)
	}
	if !strings.Contains(targets[1], "freq=354") || !strings.Contains(targets[1], "x_pmt=44") {
		t.Fatalf("SETUP target did not preserve query: %q", targets[1])
	}
	if !strings.Contains(targets[4], "freq=354") || !strings.Contains(targets[4], "x_pmt=44") {
		t.Fatalf("PLAY target did not preserve query: %q", targets[4])
	}
	if !strings.Contains(targets[5], "freq=354") || !strings.Contains(targets[5], "x_pmt=44") {
		t.Fatalf("TEARDOWN target did not preserve query: %q", targets[5])
	}
	if got := headers[1]["transport"]; !strings.Contains(got, "RTP/AVP/TCP;unicast;interleaved=0-1") {
		t.Fatalf("first SETUP transport = %q", got)
	}
	if got := headers[2]["transport"]; !strings.Contains(got, "RTP/AVP/TCP;interleaved=0-1") {
		t.Fatalf("second SETUP transport = %q", got)
	}
	if got := headers[3]["transport"]; !strings.Contains(got, "client_port=") {
		t.Fatalf("UDP SETUP transport = %q", got)
	}
	if got, want := headers[5]["session"], "12345678"; got != want {
		t.Fatalf("TEARDOWN session = %q, want %q", got, want)
	}
	if !logger.has("info", "negotiated relay transport") {
		t.Fatalf("expected negotiated-transport log")
	}
	call, ok := logger.find("info", "negotiated relay transport")
	if !ok {
		t.Fatal("expected negotiated-transport log context")
	}
	contextMap, ok := call.context.(map[string]any)
	if !ok {
		t.Fatalf("unexpected negotiated-transport context type %T", call.context)
	}
	if got, want := contextMap["transport"], "udp"; got != want {
		t.Fatalf("transport log = %#v, want %q", contextMap, want)
	}
	if !logger.has("info", "rtsp relay media started") {
		t.Fatalf("expected media-start log")
	}
	if !logger.has("info", "rtsp relay media ended") {
		t.Fatalf("expected media-end summary")
	}
}

func TestRelayFallsBackWhenTcpSetupSucceedsButNegotiatesUdpTransport(t *testing.T) {
	tcpPort := reserveTCPPort(t)
	serverRtpPort := reserveUDPPort(t)
	serverRtcpPort := reserveUDPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream?freq=354&x_pmt=44", tcpPort)
	tsPayload := buildTsPacket(0x55)

	logger := &testLogger{}
	var mu sync.Mutex
	headers := make([]map[string]string, 0, 8)
	var udpClientPort int

	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	sendDone := make(chan struct{})
	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		mu.Lock()
		headers = append(headers, requestHeaders)
		mu.Unlock()

		cseq := requestHeaders["cseq"]
		if cseq == "" {
			cseq = "1"
		}

		switch method {
		case "DESCRIBE":
			sdp := strings.Join([]string{
				"v=0",
				"o=- 0 0 IN IP4 127.0.0.1",
				"s=octopus",
				"t=0 0",
				"a=control:*",
				"m=video 0 RTP/AVP 33",
				"c=IN IP4 0.0.0.0",
				"a=control:track1",
			}, "\r\n")
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Content-Type: application/sdp",
				fmt.Sprintf("Content-Length: %d", len(sdp)),
				"",
				sdp,
			}, "\r\n"))
		case "SETUP":
			transport := requestHeaders["transport"]
			switch {
			case strings.Contains(transport, "RTP/AVP/TCP"):
				writeResponse(strings.Join([]string{
					"RTSP/1.0 200 OK",
					"CSeq: " + cseq,
					"Session: 12345678",
					fmt.Sprintf("Transport: RTP/AVP;unicast;server_port=%d-%d", serverRtpPort, serverRtcpPort),
					"",
					"",
				}, "\r\n"))
			case strings.Contains(transport, "client_port="):
				udpClientPort = parseClientPort(t, transport)
				writeResponse(strings.Join([]string{
					"RTSP/1.0 200 OK",
					"CSeq: " + cseq,
					"Session: 12345678",
					fmt.Sprintf("Transport: RTP/AVP;unicast;client_port=%d-%d;server_port=%d-%d", udpClientPort, udpClientPort+1, serverRtpPort, serverRtcpPort),
					"",
					"",
				}, "\r\n"))
			default:
				t.Fatalf("unexpected transport header: %q", transport)
			}
		case "PLAY":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
			udpConn := mustDialUDP(t, udpClientPort)
			defer udpConn.Close()
			_, _ = udpConn.Write(buildRtpPacket(tsPayload, 1))
			close(sendDone)
		case "TEARDOWN":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
		default:
			t.Fatalf("unexpected RTSP method %q", method)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	recorder := httptest.NewRecorder()
	if err := Relay(ctx, recorder, aggregateURL, logger); err != nil {
		t.Fatalf("Relay() error = %v", err)
	}

	<-sendDone

	if got := recorder.Body.String(); got != string(tsPayload) {
		t.Fatalf("unexpected body, got %d bytes", len(got))
	}

	mu.Lock()
	defer mu.Unlock()
	sawUDPSetup := false
	for _, header := range headers {
		if transport := header["transport"]; strings.Contains(transport, "client_port=") {
			sawUDPSetup = true
		}
	}
	if !sawUDPSetup {
		t.Fatal("expected a UDP client_port SETUP after TCP candidates negotiated UDP transport")
	}
}

func TestRelayRejectsUdpSetupWithoutUsableTransportHeader(t *testing.T) {
	tcpPort := reserveTCPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream?freq=354&x_pmt=44", tcpPort)

	logger := &testLogger{}
	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		cseq := requestHeaders["cseq"]
		if cseq == "" {
			cseq = "1"
		}

		switch method {
		case "DESCRIBE":
			sdp := strings.Join([]string{
				"v=0",
				"o=- 0 0 IN IP4 127.0.0.1",
				"s=octopus",
				"t=0 0",
				"a=control:*",
				"m=video 0 RTP/AVP 33",
				"c=IN IP4 0.0.0.0",
				"a=control:track1",
			}, "\r\n")
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Content-Type: application/sdp",
				fmt.Sprintf("Content-Length: %d", len(sdp)),
				"",
				sdp,
			}, "\r\n"))
		case "SETUP":
			transport := requestHeaders["transport"]
			switch {
			case strings.Contains(transport, "RTP/AVP/TCP"):
				writeResponse(strings.Join([]string{
					"RTSP/1.0 461 Unsupported Transport",
					"CSeq: " + cseq,
					"",
					"",
				}, "\r\n"))
			case strings.Contains(transport, "client_port="):
				writeResponse(strings.Join([]string{
					"RTSP/1.0 200 OK",
					"CSeq: " + cseq,
					"Session: 12345678",
					"",
					"",
				}, "\r\n"))
			default:
				t.Fatalf("unexpected transport header: %q", transport)
			}
		default:
			t.Fatalf("unexpected RTSP method %q", method)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	recorder := httptest.NewRecorder()
	err := Relay(ctx, recorder, aggregateURL, logger)
	if err == nil {
		t.Fatal("expected relay setup to fail without a usable UDP transport header")
	}
}

func TestRelaySendsTeardownOnContextCancel(t *testing.T) {
	tcpPort := reserveTCPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream?freq=354&x_pmt=44", tcpPort)
	tsPayload := buildTsPacket(0x66)

	logger := &testLogger{}
	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	playStarted := make(chan struct{})
	teardownSeen := make(chan map[string]string, 1)

	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		cseq := requestHeaders["cseq"]
		if cseq == "" {
			cseq = "1"
		}

		switch method {
		case "DESCRIBE":
			sdp := strings.Join([]string{
				"v=0",
				"o=- 0 0 IN IP4 127.0.0.1",
				"s=octopus",
				"t=0 0",
				"a=control:*",
				"m=video 0 RTP/AVP 33",
				"c=IN IP4 0.0.0.0",
				"a=control:track1",
			}, "\r\n")
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Content-Type: application/sdp",
				fmt.Sprintf("Content-Length: %d", len(sdp)),
				"",
				sdp,
			}, "\r\n"))
		case "SETUP":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"Transport: RTP/AVP/TCP;interleaved=0-1",
				"",
				"",
			}, "\r\n"))
		case "PLAY":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
			writeResponse(string(buildInterleavedFrame(0, buildRtpPacket(tsPayload, 1))))
			select {
			case <-playStarted:
			default:
				close(playStarted)
			}
		case "TEARDOWN":
			select {
			case teardownSeen <- requestHeaders:
			default:
			}
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
		default:
			t.Fatalf("unexpected RTSP method %q target %q", method, target)
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	recorder := httptest.NewRecorder()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Relay(ctx, recorder, aggregateURL, logger)
	}()

	select {
	case <-playStarted:
	case <-time.After(time.Second):
		t.Fatal("expected PLAY to start")
	}

	deadline := time.Now().Add(time.Second)
	for !logger.has("info", "rtsp relay media started") {
		if time.Now().After(deadline) {
			t.Fatal("expected relay media to start before cancellation")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Relay() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("expected relay to stop after context cancellation")
	}

	select {
	case headers := <-teardownSeen:
		if got, want := headers["session"], "12345678"; got != want {
			t.Fatalf("TEARDOWN session = %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("expected TEARDOWN after context cancellation")
	}
}

func TestRelaySendsTeardownWhenPlayFails(t *testing.T) {
	tcpPort := reserveTCPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream?freq=354&x_pmt=44", tcpPort)

	logger := &testLogger{}
	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	teardownSeen := make(chan map[string]string, 1)

	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		cseq := requestHeaders["cseq"]
		if cseq == "" {
			cseq = "1"
		}

		switch method {
		case "DESCRIBE":
			sdp := strings.Join([]string{
				"v=0",
				"o=- 0 0 IN IP4 127.0.0.1",
				"s=octopus",
				"t=0 0",
				"a=control:*",
				"m=video 0 RTP/AVP 33",
				"c=IN IP4 0.0.0.0",
				"a=control:track1",
			}, "\r\n")
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Content-Type: application/sdp",
				fmt.Sprintf("Content-Length: %d", len(sdp)),
				"",
				sdp,
			}, "\r\n"))
		case "SETUP":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"Transport: RTP/AVP/TCP;interleaved=0-1",
				"",
				"",
			}, "\r\n"))
		case "PLAY":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 457 Invalid Session",
				"CSeq: " + cseq,
				"",
				"",
			}, "\r\n"))
		case "TEARDOWN":
			select {
			case teardownSeen <- requestHeaders:
			default:
			}
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
		default:
			t.Fatalf("unexpected RTSP method %q target %q", method, target)
		}
	})

	recorder := httptest.NewRecorder()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Relay(context.Background(), recorder, aggregateURL, logger)
	}()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected Relay() to return an error when PLAY fails")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected Relay() to return after PLAY failure")
	}

	select {
	case headers := <-teardownSeen:
		if got, want := headers["session"], "12345678"; got != want {
			t.Fatalf("TEARDOWN session = %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("expected TEARDOWN after PLAY failure")
	}
}

func TestRelayTimesOutWaitingForRtspResponse(t *testing.T) {
	setTestDuration(t, &rtspResponseTimeout, 200*time.Millisecond)

	tcpPort := reserveTCPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream", tcpPort)

	logger := &testLogger{}
	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	recorder := httptest.NewRecorder()
	err := Relay(ctx, recorder, aggregateURL, logger)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected relay to fail when the server never answers")
	}
	if elapsed >= time.Second {
		t.Fatalf("relay took %v to fail, expected it to respect the response timeout", elapsed)
	}
}

func TestRelayTcpStreamEndsCleanlyAfterIdleTimeout(t *testing.T) {
	setTestDuration(t, &tcpFirstPacketTimeout, 500*time.Millisecond)
	setTestDuration(t, &tcpIdleTimeout, 300*time.Millisecond)

	tcpPort := reserveTCPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream", tcpPort)
	tsPayload := buildTsPacket(0x77)

	logger := &testLogger{}
	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		cseq := requestHeaders["cseq"]
		if cseq == "" {
			cseq = "1"
		}

		switch method {
		case "DESCRIBE":
			sdp := strings.Join([]string{
				"v=0",
				"o=- 0 0 IN IP4 127.0.0.1",
				"s=octopus",
				"t=0 0",
				"a=control:*",
				"m=video 0 RTP/AVP 33",
				"c=IN IP4 0.0.0.0",
				"a=control:track1",
			}, "\r\n")
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Content-Type: application/sdp",
				fmt.Sprintf("Content-Length: %d", len(sdp)),
				"",
				sdp,
			}, "\r\n"))
		case "SETUP":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"Transport: RTP/AVP/TCP;interleaved=0-1",
				"",
				"",
			}, "\r\n"))
		case "PLAY":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
			writeResponse(string(buildInterleavedFrame(0, buildRtpPacket(tsPayload, 1))))
		case "TEARDOWN":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
		default:
			t.Fatalf("unexpected RTSP method %q", method)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	recorder := httptest.NewRecorder()
	err := Relay(ctx, recorder, aggregateURL, logger)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Relay() error = %v", err)
	}
	if got := recorder.Body.String(); got != string(tsPayload) {
		t.Fatalf("unexpected body, got %d bytes", len(got))
	}
	if !logger.has("info", "rtsp relay media started") {
		t.Fatal("expected media-start log")
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("relay took %v to finish, expected the idle timeout to end the stream", elapsed)
	}
}

func TestRelayTcpStreamDropsInvalidRtpPackets(t *testing.T) {
	setTestDuration(t, &tcpFirstPacketTimeout, 500*time.Millisecond)
	setTestDuration(t, &tcpIdleTimeout, 300*time.Millisecond)

	tcpPort := reserveTCPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream", tcpPort)
	tsPayload := buildTsPacket(0x88)
	invalidPacket := buildRtpPacket(tsPayload, 1)
	invalidPacket[0] = 0x40

	logger := &testLogger{}
	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		cseq := requestHeaders["cseq"]
		if cseq == "" {
			cseq = "1"
		}

		switch method {
		case "DESCRIBE":
			sdp := strings.Join([]string{
				"v=0",
				"o=- 0 0 IN IP4 127.0.0.1",
				"s=octopus",
				"t=0 0",
				"a=control:*",
				"m=video 0 RTP/AVP 33",
				"c=IN IP4 0.0.0.0",
				"a=control:track1",
			}, "\r\n")
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Content-Type: application/sdp",
				fmt.Sprintf("Content-Length: %d", len(sdp)),
				"",
				sdp,
			}, "\r\n"))
		case "SETUP":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"Transport: RTP/AVP/TCP;interleaved=0-1",
				"",
				"",
			}, "\r\n"))
		case "PLAY":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
			writeResponse(string(buildInterleavedFrame(0, invalidPacket)))
			writeResponse(string(buildInterleavedFrame(0, buildRtpPacket(tsPayload, 2))))
		case "TEARDOWN":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
		default:
			t.Fatalf("unexpected RTSP method %q", method)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	recorder := httptest.NewRecorder()
	err := Relay(ctx, recorder, aggregateURL, logger)
	if err != nil {
		t.Fatalf("Relay() error = %v", err)
	}
	if got := recorder.Body.String(); got != string(tsPayload) {
		t.Fatalf("unexpected body, got %d bytes", len(got))
	}
	if !logger.has("info", "rtsp relay media started") {
		t.Fatal("expected media-start log")
	}
}

func TestRelayTcpStreamTimesOutWaitingForFirstPacket(t *testing.T) {
	setTestDuration(t, &tcpFirstPacketTimeout, 300*time.Millisecond)

	tcpPort := reserveTCPPort(t)
	aggregateURL := fmt.Sprintf("rtsp://127.0.0.1:%d/stream", tcpPort)

	logger := &testLogger{}
	listener := mustListenTCP(t, tcpPort)
	defer listener.Close()

	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		cseq := requestHeaders["cseq"]
		if cseq == "" {
			cseq = "1"
		}

		switch method {
		case "DESCRIBE":
			sdp := strings.Join([]string{
				"v=0",
				"o=- 0 0 IN IP4 127.0.0.1",
				"s=octopus",
				"t=0 0",
				"a=control:*",
				"m=video 0 RTP/AVP 33",
				"c=IN IP4 0.0.0.0",
				"a=control:track1",
			}, "\r\n")
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Content-Type: application/sdp",
				fmt.Sprintf("Content-Length: %d", len(sdp)),
				"",
				sdp,
			}, "\r\n"))
		case "SETUP":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"Transport: RTP/AVP/TCP;interleaved=0-1",
				"",
				"",
			}, "\r\n"))
		case "PLAY":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
		case "TEARDOWN":
			writeResponse(strings.Join([]string{
				"RTSP/1.0 200 OK",
				"CSeq: " + cseq,
				"Session: 12345678",
				"",
				"",
			}, "\r\n"))
		default:
			t.Fatalf("unexpected RTSP method %q", method)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	recorder := httptest.NewRecorder()
	err := Relay(ctx, recorder, aggregateURL, logger)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected relay to fail when no RTP packet arrives")
	}
	if !strings.Contains(err.Error(), "first RTP packet") {
		t.Fatalf("error = %v, want it to mention the first RTP packet timeout", err)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("relay took %v to fail, expected the first-packet timeout", elapsed)
	}
}

func TestRelayDiagnosticsLogsGapsAndSummary(t *testing.T) {
	logger := &testLogger{}
	diagnostics := createRelayDiagnostics(logger, "tcp", "rtsp://127.0.0.1:554/stream")

	diagnostics.recordRtpPacket(buildRtpPacket(buildTsPacket(0x11), 1))
	diagnostics.recordRtpPacket(buildRtpPacket(buildTsPacket(0x22), 3))

	badSync := make([]byte, 188)
	badSync[0] = 0x00
	diagnostics.recordTsPayload(badSync)

	pidPacket := buildTsPacket(0x33)
	pidPacket[1] = 0x00
	pidPacket[2] = 0x01
	pidPacket[3] = 0x10
	diagnostics.recordTsPayload(pidPacket)
	pidPacket[3] = 0x12
	diagnostics.recordTsPayload(pidPacket)

	diagnostics.finish()

	if !logger.has("warn", "rtsp relay detected RTP sequence gap") {
		t.Fatalf("expected RTP gap warning")
	}
	if !logger.has("warn", "rtsp relay detected MPEG-TS sync loss") {
		t.Fatalf("expected MPEG-TS sync warning")
	}
	if !logger.has("warn", "rtsp relay detected MPEG-TS continuity mismatch") {
		t.Fatalf("expected continuity warning")
	}
	if !logger.has("info", "rtsp relay media ended") {
		t.Fatalf("expected summary log")
	}
}

func TestRelayDiagnosticsIgnoresLatePacketWhenCountingLoss(t *testing.T) {
	logger := &testLogger{}
	diagnostics := createRelayDiagnostics(logger, "udp", "rtsp://127.0.0.1:554/stream")

	diagnostics.recordRtpPacket(buildRtpPacket(buildTsPacket(0x11), 2))
	diagnostics.recordRtpPacket(buildRtpPacket(buildTsPacket(0x22), 1))
	diagnostics.finish()

	if logger.has("warn", "rtsp relay detected RTP sequence gap") {
		t.Fatal("did not expect an RTP gap warning for a late packet")
	}

	call, ok := logger.find("info", "rtsp relay media ended")
	if !ok {
		t.Fatal("expected a relay summary log to inspect")
	}
	contextMap, ok := call.context.(map[string]any)
	if !ok {
		t.Fatalf("unexpected summary context type %T", call.context)
	}
	if got := contextMap["rtpMissingPacketCount"]; got != 0 {
		t.Fatalf("late packet should not count as loss: %#v", contextMap)
	}
}

func TestRelayDiagnosticsHonorsTsDiscontinuityIndicator(t *testing.T) {
	logger := &testLogger{}
	diagnostics := createRelayDiagnostics(logger, "udp", "rtsp://127.0.0.1:554/stream")

	first := buildTsPacket(0x11)
	first[1] = 0x00
	first[2] = 0x2a
	first[3] = 0x10
	diagnostics.recordTsPayload(first)

	discontinuity := buildTsPacket(0x22)
	discontinuity[1] = 0x00
	discontinuity[2] = 0x2a
	discontinuity[3] = 0x32
	discontinuity[4] = 1
	discontinuity[5] = 0x80
	diagnostics.recordTsPayload(discontinuity)
	diagnostics.finish()

	if logger.has("warn", "rtsp relay detected MPEG-TS continuity mismatch") {
		t.Fatal("did not expect a continuity warning when discontinuity_indicator is set")
	}
}

func TestRelayDiagnosticsHonorsAdaptationOnlyTsDiscontinuityIndicator(t *testing.T) {
	logger := &testLogger{}
	diagnostics := createRelayDiagnostics(logger, "udp", "rtsp://127.0.0.1:554/stream")

	first := buildTsPacket(0x11)
	first[1] = 0x00
	first[2] = 0x2b
	first[3] = 0x10
	diagnostics.recordTsPayload(first)

	adaptationOnly := buildTsPacket(0x22)
	adaptationOnly[1] = 0x00
	adaptationOnly[2] = 0x2b
	adaptationOnly[3] = 0x20
	adaptationOnly[4] = 1
	adaptationOnly[5] = 0x80
	diagnostics.recordTsPayload(adaptationOnly)

	nextPayload := buildTsPacket(0x33)
	nextPayload[1] = 0x00
	nextPayload[2] = 0x2b
	nextPayload[3] = 0x17
	diagnostics.recordTsPayload(nextPayload)
	diagnostics.finish()

	if logger.has("warn", "rtsp relay detected MPEG-TS continuity mismatch") {
		t.Fatal("did not expect a continuity warning after an adaptation-only discontinuity packet")
	}
}

func TestUdpRtpReorderBufferCloseStopsPendingFlushTimer(t *testing.T) {
	var (
		mu        sync.Mutex
		sequences []uint16
	)
	buffer := newUdpRtpReorderBuffer(func(packet []byte) {
		mu.Lock()
		defer mu.Unlock()
		sequences = append(sequences, uint16(packet[2])<<8|uint16(packet[3]))
	})

	buffer.push(buildRtpPacket(buildTsPacket(0x11), 1))
	buffer.push(buildRtpPacket(buildTsPacket(0x22), 3))
	buffer.close()
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if got, want := fmt.Sprint(sequences), "[1 3]"; got != want {
		t.Fatalf("unexpected sequence order after close: got %s want %s", got, want)
	}
}

func TestPumpUdpStopsPromptlyOnContextCancel(t *testing.T) {
	transport, err := createUdpTransport()
	if err != nil {
		t.Fatalf("createUdpTransport() error = %v", err)
	}
	defer transport.close()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- pumpUdp(ctx, transport, func([]byte) error { return nil })
	}()

	time.AfterFunc(50*time.Millisecond, cancel)

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected context cancellation error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(300 * time.Millisecond):
		transport.close()
		t.Fatal("pumpUdp did not stop promptly after context cancellation")
	}
}

func TestPumpUdpReturnsHandlerError(t *testing.T) {
	transport, err := createUdpTransport()
	if err != nil {
		t.Fatalf("createUdpTransport() error = %v", err)
	}
	defer transport.close()

	sentinel := errors.New("write failed")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- pumpUdp(ctx, transport, func([]byte) error { return sentinel })
	}()

	sender := mustDialUDP(t, transport.clientRtpPort)
	defer sender.Close()
	if _, err := sender.Write(buildRtpPacket(buildTsPacket(0x44), 1)); err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, sentinel) {
			t.Fatalf("error = %v, want %v", err, sentinel)
		}
	case <-time.After(300 * time.Millisecond):
		transport.close()
		t.Fatal("pumpUdp did not return the handler error")
	}
}

func TestPumpUdpDropsInvalidRtpPackets(t *testing.T) {
	transport, err := createUdpTransport()
	if err != nil {
		t.Fatalf("createUdpTransport() error = %v", err)
	}
	defer transport.close()

	var (
		mu        sync.Mutex
		sequences []uint16
	)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- pumpUdp(ctx, transport, func(packet []byte) error {
			mu.Lock()
			defer mu.Unlock()
			sequences = append(sequences, parseRtpSequence(packet))
			return nil
		})
	}()

	sender := mustDialUDP(t, transport.clientRtpPort)
	defer sender.Close()

	invalidPackets := [][]byte{
		{1, 2},
		[]byte("not an rtp packet"),
	}
	for _, packet := range invalidPackets {
		if _, err := sender.Write(packet); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
	}
	if _, err := sender.Write(buildRtpPacket(buildTsPacket(0x11), 7)); err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	got := fmt.Sprint(sequences)
	mu.Unlock()
	if got != "[7]" {
		t.Fatalf("unexpected delivered sequences: got %s want [7]", got)
	}

	select {
	case err := <-errCh:
		t.Fatalf("pumpUdp stopped on invalid packets: %v", err)
	default:
	}
}

func TestPumpInterleavedHandlesChunkedAndPartialReads(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	connection := newRtspConnection(client)

	sentinel := errors.New("stop pumping")

	smallFrame := buildInterleavedFrame(0, buildRtpPacket(buildTsPacket(0x11), 1))
	keepAlive := []byte("RTSP/1.0 200 OK\r\n\r\n")
	largeFrame := buildInterleavedFrame(0, buildRtpPacket(make([]byte, 5000), 2))

	var payloads [][]byte
	errCh := make(chan error, 1)
	go func() {
		errCh <- connection.pumpInterleaved(context.Background(), func(payload []byte) error {
			payloads = append(payloads, payload)
			if len(payloads) == 2 {
				return sentinel
			}
			return nil
		})
	}()

	go func() {
		writeInChunks(t, server, smallFrame, 50)
		writeInChunks(t, server, keepAlive, 7)
		writeInChunks(t, server, largeFrame, 1000)
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, sentinel) {
			t.Fatalf("pumpInterleaved() error = %v, want %v", err, sentinel)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pumpInterleaved did not finish")
	}

	if len(payloads) != 2 {
		t.Fatalf("got %d payloads, want 2", len(payloads))
	}
	if !bytes.Equal(payloads[0], smallFrame[4:]) {
		t.Fatalf("first payload = %d bytes, want %d bytes", len(payloads[0]), len(smallFrame)-4)
	}
	if !bytes.Equal(payloads[1], largeFrame[4:]) {
		t.Fatalf("second payload = %d bytes, want %d bytes", len(payloads[1]), len(largeFrame)-4)
	}
}

func TestPumpInterleavedDropsLeadingGarbage(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	connection := newRtspConnection(client)

	frame := buildInterleavedFrame(0, buildRtpPacket(buildTsPacket(0x11), 1))
	sentinel := errors.New("stop pumping")

	var payloads [][]byte
	errCh := make(chan error, 1)
	go func() {
		errCh <- connection.pumpInterleaved(context.Background(), func(payload []byte) error {
			payloads = append(payloads, payload)
			return sentinel
		})
	}()

	go func() {
		_, _ = server.Write([]byte("garbage!"))
		_, _ = server.Write(frame)
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, sentinel) {
			t.Fatalf("pumpInterleaved() error = %v, want %v", err, sentinel)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pumpInterleaved did not finish")
	}

	if len(payloads) != 1 {
		t.Fatalf("got %d payloads, want 1", len(payloads))
	}
	if !bytes.Equal(payloads[0], frame[4:]) {
		t.Fatalf("payload = %d bytes, want %d bytes", len(payloads[0]), len(frame)-4)
	}
}

func TestPumpInterleavedSkipsStrayFrameMarker(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	connection := newRtspConnection(client)
	frame := buildInterleavedFrame(0, buildRtpPacket(buildTsPacket(0x11), 1))
	sentinel := errors.New("stop pumping")

	var payload []byte
	errCh := make(chan error, 1)
	go func() {
		errCh <- connection.pumpInterleaved(context.Background(), func(packet []byte) error {
			payload = packet
			return sentinel
		})
	}()

	// The stray marker claims a frame of about 60 KB, and arrives in two halves.
	go func() {
		_, _ = server.Write([]byte("xx$\x00"))
		_, _ = server.Write([]byte("\xf0\x00\x01yy"))
		_, _ = server.Write(frame)
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, sentinel) {
			t.Fatalf("pumpInterleaved() error = %v, want %v", err, sentinel)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pumpInterleaved waited for a false frame")
	}
	if !bytes.Equal(payload, frame[4:]) {
		t.Fatalf("payload = %d bytes, want %d bytes", len(payload), len(frame)-4)
	}
}

func TestPumpInterleavedOnlyMediaExtendsTheDeadline(t *testing.T) {
	setTestDuration(t, &tcpFirstPacketTimeout, 200*time.Millisecond)
	setTestDuration(t, &tcpIdleTimeout, 200*time.Millisecond)

	for _, test := range []struct {
		name    string
		media   bool
		wantErr bool
	}{
		{name: "before the first packet", wantErr: true},
		{name: "after the first packet", media: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()

			connection := newRtspConnection(client)
			errCh := make(chan error, 1)
			go func() {
				errCh <- connection.pumpInterleaved(context.Background(), func([]byte) error { return nil })
			}()

			go func() {
				if test.media {
					_, _ = server.Write(buildInterleavedFrame(0, buildRtpPacket(buildTsPacket(0x11), 1)))
				}
				rtcp := buildInterleavedFrame(1, []byte{0x80, 200, 0, 1, 0, 0, 0, 1})
				for {
					if _, err := server.Write(rtcp); err != nil {
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()

			select {
			case err := <-errCh:
				if (err != nil) != test.wantErr {
					t.Fatalf("pumpInterleaved() error = %v, want error %v", err, test.wantErr)
				}
			case <-time.After(time.Second):
				t.Fatal("RTCP packets kept the silent stream open")
			}
		})
	}
}

func TestTeardownWaitsForItsAnswerAfterALateCancel(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	connection := newRtspConnection(client)
	connection.beginTeardown()
	connection.abortReads()

	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = server.Write([]byte("RTSP/1.0 200 OK\r\n\r\n"))
	}()
	if _, err := connection.readResponse(); err != nil {
		t.Fatalf("readResponse() error = %v, want the answer to TEARDOWN", err)
	}
}

func TestRelayErrorLeavesOutTheStreamURL(t *testing.T) {
	err := Relay(context.Background(), httptest.NewRecorder(), "rtsp://user:secret@tuner:bad/stream", &testLogger{})
	if err == nil {
		t.Fatal("expected Relay() to reject the URL")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error contains the password: %v", err)
	}
}

func TestRelayStopsAfterUnansweredSetup(t *testing.T) {
	setTestDuration(t, &rtspResponseTimeout, 150*time.Millisecond)

	listener := mustListenTCP(t, reserveTCPPort(t))
	defer listener.Close()

	setups := make(chan string, 8)
	go serveRtspFixture(t, listener, func(method, target string, requestHeaders map[string]string, writeResponse func(string)) {
		switch method {
		case "DESCRIBE":
			sdp := "v=0\r\nm=video 0 RTP/AVP 33\r\na=control:track1"
			writeResponse(fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: 1\r\nContent-Length: %d\r\n\r\n%s", len(sdp), sdp))
		case "SETUP":
			setups <- requestHeaders["transport"]
		}
	})

	err := Relay(context.Background(), httptest.NewRecorder(), "rtsp://"+listener.Addr().String()+"/stream", &testLogger{})
	if err == nil {
		t.Fatal("expected Relay() to fail when SETUP is never answered")
	}
	if got := len(setups); got != 1 {
		t.Fatalf("got %d SETUP requests, want 1: a late answer would be taken for the next request", got)
	}
}

func TestConnectRtspSocketStopsWithTheContext(t *testing.T) {
	// A listener that never answers the TLS handshake keeps the connect call waiting.
	listener := mustListenTCP(t, reserveTCPPort(t))
	defer listener.Close()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	socket, err := connectRtspSocket(ctx, mustParseURL(t, "rtsps://"+listener.Addr().String()+"/stream"))
	if err == nil {
		socket.Close()
		t.Fatal("expected connectRtspSocket() to fail")
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("connect took %v to stop after the client left", elapsed)
	}
}

func TestReadResponseRejectsInvalidContentLength(t *testing.T) {
	t.Run("negative", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()

		connection := newRtspConnection(client)
		go func() {
			_, _ = server.Write([]byte("RTSP/1.0 200 OK\r\nContent-Length: -5\r\n\r\n"))
		}()

		if _, err := connection.readResponse(); err == nil {
			t.Fatal("readResponse() error = nil, want error for negative Content-Length")
		}
	})

	t.Run("too large", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()

		connection := newRtspConnection(client)
		go func() {
			_, _ = server.Write([]byte("RTSP/1.0 200 OK\r\nContent-Length: 1099511627776\r\n\r\n"))
		}()

		errCh := make(chan error, 1)
		go func() {
			_, err := connection.readResponse()
			errCh <- err
		}()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("readResponse() error = nil, want error for oversized Content-Length")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("readResponse() did not reject an oversized Content-Length")
		}
	})
}

func writeInChunks(t *testing.T, conn net.Conn, data []byte, chunkSize int) {
	t.Helper()

	for len(data) > 0 {
		chunk := chunkSize
		if chunk > len(data) {
			chunk = len(data)
		}
		if _, err := conn.Write(data[:chunk]); err != nil {
			t.Errorf("Write() error = %v", err)
			return
		}
		data = data[chunk:]
	}
}

func reserveTCPPort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	defer listener.Close()

	return listener.Addr().(*net.TCPAddr).Port
}

func reserveUDPPort(t *testing.T) int {
	t.Helper()

	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket() error = %v", err)
	}
	defer conn.Close()

	return conn.LocalAddr().(*net.UDPAddr).Port
}

func buildTsPacket(value byte) []byte {
	packet := make([]byte, 188)
	packet[0] = 0x47
	for i := 1; i < len(packet); i++ {
		packet[i] = value
	}
	return packet
}

func buildRtpPacket(payload []byte, sequenceNumber uint16) []byte {
	header := make([]byte, 12)
	header[0] = 0x80
	header[1] = 33
	header[2] = byte(sequenceNumber >> 8)
	header[3] = byte(sequenceNumber)
	return append(header, payload...)
}

func buildInterleavedFrame(channel byte, payload []byte) []byte {
	frame := make([]byte, 4+len(payload))
	frame[0] = 0x24
	frame[1] = channel
	frame[2] = byte(len(payload) >> 8)
	frame[3] = byte(len(payload))
	copy(frame[4:], payload)
	return frame
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()

	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("Parse(%q) error = %v", raw, err)
	}
	return parsed
}

func mustListenTCP(t *testing.T, port int) net.Listener {
	t.Helper()

	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	return listener
}

func serveRtspFixture(t *testing.T, listener net.Listener, handle func(method, target string, requestHeaders map[string]string, writeResponse func(string))) {
	t.Helper()

	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			reader := bufio.NewReader(c)
			for {
				method, target, headers, ok := readRtspRequest(reader)
				if !ok {
					return
				}
				handle(method, target, headers, func(response string) {
					_, _ = c.Write([]byte(response))
				})
			}
		}(conn)
	}
}

func readRtspRequest(reader *bufio.Reader) (string, string, map[string]string, bool) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", "", nil, false
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", "", nil, false
	}

	fields := strings.Fields(line)
	if len(fields) < 2 {
		return "", "", nil, false
	}

	headers := make(map[string]string)
	for {
		headerLine, err := reader.ReadString('\n')
		if err != nil {
			return "", "", nil, false
		}
		headerLine = strings.TrimRight(headerLine, "\r\n")
		if headerLine == "" {
			break
		}
		if idx := strings.IndexByte(headerLine, ':'); idx > 0 {
			headers[strings.ToLower(strings.TrimSpace(headerLine[:idx]))] = strings.TrimSpace(headerLine[idx+1:])
		}
	}

	return fields[0], fields[1], headers, true
}

func parseClientPort(t *testing.T, transport string) int {
	t.Helper()

	var first, second int
	if _, err := fmt.Sscanf(transport, "RTP/AVP;unicast;client_port=%d-%d", &first, &second); err != nil {
		t.Fatalf("parse client_port from %q: %v", transport, err)
	}
	if first%2 != 0 {
		t.Fatalf("expected even RTP port, got %d", first)
	}
	if second != first+1 {
		t.Fatalf("expected RTCP port %d, got %d", first+1, second)
	}
	return first
}

func setTestDuration(t *testing.T, target *time.Duration, value time.Duration) {
	t.Helper()

	original := *target
	*target = value
	t.Cleanup(func() { *target = original })
}

func mustDialUDP(t *testing.T, port int) *net.UDPConn {
	t.Helper()

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
	if err != nil {
		t.Fatalf("DialUDP() error = %v", err)
	}
	return conn
}
