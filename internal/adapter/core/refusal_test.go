package core_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
)

// A typed refusal of a header's Decode, which a row with CloseAfter answers,
// sends its status and then closes the connection (RFC 20 §4.7). These tests
// run testproto's closing protocol, whose OpRefuse header decodes whole and
// comes back with the typed refusal.

// closing is testproto's bare protocol whose stages' table closes after the
// reply on the rows a refusal reaches.
func closing(d adapter.Deps) core.Protocol {
	return testproto.New(d).WithClosingRefusals().Bare()
}

// refuse is a request core refuses as its header decodes, under id.
func refuse(id uint64) testproto.Msg {
	return testproto.Msg{Op: testproto.OpRefuse, Version: 1, ID: id}
}

// noHeader is a record of one byte, which decodes to no header.
var noHeader = []byte{0, 0, 0, 1, 0}

// closingServer is testServer over closing.
func closingServer(t *testing.T, d adapter.Deps) (*core.Server, core.Listener) {
	t.Helper()
	srv, l := protoServer(t, d, settings.DefaultNFS(), closing(d))
	core.Serving(srv)

	return srv, l
}

// statusThenEnd fails the test unless the client reads one reply, to id, with
// status, and then the end of the connection with nothing more.
func statusThenEnd(t *testing.T, c *testproto.Client, id uint64, status core.Status) {
	t.Helper()

	rs, err := c.Recv()
	if err != nil || len(rs) != 1 || rs[0].ID != id || rs[0].Status != status {
		t.Errorf(
			"the client read %+v, %v; want one reply to %d with status %d",
			rs,
			err,
			id,
			status,
		)

		return
	}

	if rs, err := c.Recv(); !errors.Is(err, io.EOF) || len(rs) != 0 {
		t.Errorf(
			"after the status the client read %+v, %v; want the end of the connection",
			rs,
			err,
		)
	}
}

// endsAfter is a connection whose read returns io.EOF once n bytes were read:
// a client that wrote n bytes and shut its write side, which a pipe cannot do.
type endsAfter struct {
	net.Conn
	left int
}

func (c *endsAfter) Read(b []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}

	n, err := c.Conn.Read(b[:min(len(b), c.left)])
	c.left -= n

	return n, err
}

// A typed refusal over a real socket is answered with its row's status, and
// the connection then ends: the client reads the denial, then EOF, and the
// close counts as refusal (§4.7, §10.1). A refusal wrapped as a decode error,
// or a close before the reply, fails here.
func TestARefusedHeaderIsAnsweredThenTheConnectionCloses(t *testing.T) {
	m := metrics.New("v", "c")
	b := budgets()
	adaptertest.CheckLeaks(t, b)
	d := adapter.Deps{Metrics: m, Budgets: b}
	p := accepted{Protocol: closing(d), conns: make(chan *core.Conn, 1)}

	srv, err := core.NewServer(
		d,
		on("127.0.0.1"),
		core.Listener{Services: []string{"test"}, Network: "tcp", Protocol: p},
	)
	if err != nil {
		t.Fatal(err)
	}

	stopAtEnd(t, srv)

	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	nc, err := net.DialTimeout("tcp", srv.Addrs()[key("test")][0].String(), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = nc.Close()
	})

	_ = nc.SetReadDeadline(time.Now().Add(10 * time.Second))

	c := testproto.NewClient(nc)
	if err := c.Send(refuse(1)); err != nil {
		t.Fatal(err)
	}

	statusThenEnd(t, c, 1, testproto.StatusRefused)
	waitClosed(t, <-p.conns)
	counted(t, m, "refusal")
}

// With the reply pool full, a refusal's status waits for room on the
// connection's reader, so a record that follows is not read, and its close does
// not come before the status: the status goes out once the pool frees, then the
// connection ends, counted as refusal and not as the later record's decode
// (§4.7). A reader that goes on to the next record fails here: that record's
// close drops the status.
func TestARefusalWaitsForItsReplyBeforeALaterRecordIsRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := metrics.New("v", "c")
		b := budgets()
		b.Reply = resources.NewWaitBudget("reply", chargeOfReply(t, 8))
		adaptertest.CheckLeaks(t, b)
		srv, l := closingServer(t, adapter.Deps{Metrics: m, Budgets: b})
		conn, peer := servedConn(t, srv, &l)
		free := holdsRoom(t, b, 1)

		go func() {
			_, _ = peer.Write(append(testproto.Append(nil, refuse(1)), noHeader...))
		}()

		synctest.Wait() // the refusal's status waits for room
		free()
		synctest.Wait()
		statusThenEnd(t, testproto.NewClient(peer), 1, testproto.StatusRefused)
		waitClosed(t, conn)
		counted(t, m, "refusal")
	})
}

// Stop that starts while a refusal waits for its status's room waits for the
// refusal: the wait counts as running, so the drain does not read the
// connection quiet and close it. Once room is freed the status goes out and
// the close counts as refusal, not stop (§4.7, §10.1).
func TestStopWaitsForARefusalsStatusBeforeClosing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := metrics.New("v", "c")
		b := budgets()
		b.Reply = resources.NewWaitBudget("reply", chargeOfReply(t, 8))
		adaptertest.CheckLeaks(t, b)
		srv, l := closingServer(t, adapter.Deps{Metrics: m, Budgets: b})
		conn, peer := servedConn(t, srv, &l)
		free := holdsRoom(t, b, 1)

		go func() {
			_, _ = peer.Write(testproto.Append(nil, refuse(1)))
		}()

		synctest.Wait() // the refusal's status waits for room

		stopped := make(chan error, 1)
		go func() {
			stopped <- srv.Stop(context.Background())
		}()

		synctest.Wait() // the drain waits for the refusal
		free()
		synctest.Wait()
		statusThenEnd(t, testproto.NewClient(peer), 1, testproto.StatusRefused)
		waitClosed(t, conn)
		counted(t, m, "refusal")

		if n := pipelineRuns(conn); n != 0 {
			t.Errorf("after the refusal's close %d requests still count as running, want 0", n)
		}

		if err := <-stopped; err != nil {
			t.Fatalf("Stop: %v", err)
		}
	})
}

// The same with a client that shuts its write side after the refusal: the
// failed read does not close the connection before the status (§4.7). A reader
// that reads on counts the close as the client's and sends nothing.
func TestARefusalWaitsForItsReplyBeforeTheClientsEndIsRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := metrics.New("v", "c")
		b := budgets()
		b.Reply = resources.NewWaitBudget("reply", chargeOfReply(t, 8))
		adaptertest.CheckLeaks(t, b)
		srv, l := closingServer(t, adapter.Deps{Metrics: m, Budgets: b})
		rec := testproto.Append(nil, refuse(1))
		nc, peer := net.Pipe()

		t.Cleanup(func() {
			_ = peer.Close()
		})

		conn := core.ServeConn(srv, &endsAfter{Conn: nc, left: len(rec)}, &l)
		free := holdsRoom(t, b, 1)

		go func() {
			_, _ = peer.Write(rec)
		}()

		synctest.Wait()
		free()
		synctest.Wait()
		statusThenEnd(t, testproto.NewClient(peer), 1, testproto.StatusRefused)
		waitClosed(t, conn)
		counted(t, m, "refusal")
	})
}

// A status that waits the thirty seconds for a reply buffer, or for the
// connection's one status wait, and finds none still closes the connection,
// counted as that wait says and not as refusal: nothing was sent, so the close
// is no refusal's (§4.7, §6.4).
func TestARefusalThatFindsNoBufferInTimeCountsAsTheWait(t *testing.T) {
	for _, reason := range []string{"reply_wait", "status_wait"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := metrics.New("v", "c")
				b := budgets()
				b.Reply = resources.NewWaitBudget("reply", 0)
				adaptertest.CheckLeaks(t, b)
				srv, l := closingServer(t, adapter.Deps{Metrics: m, Budgets: b})
				clk := newManualClock()
				core.SetServerClock(srv, clk)
				conn, peer := servedConn(t, srv, &l)
				conn.Established()

				if reason == "status_wait" {
					defer core.ConnPipeline(conn).HoldStatusWait()()
				}

				if _, err := peer.Write(testproto.Append(nil, refuse(1))); err != nil {
					t.Fatal(err)
				}

				synctest.Wait() // the status waits, its deadline armed
				clk.Advance(30 * time.Second)
				synctest.Wait()
				waitClosed(t, conn)
				counted(t, m, reason)

				if rs, err := testproto.NewClient(peer).Recv(); !errors.Is(err, io.EOF) ||
					len(rs) != 0 {
					t.Errorf(
						"the client read %+v, %v; want the end of the connection and no reply",
						rs,
						err,
					)
				}
			})
		})
	}
}

// A reply already handed to the writer goes out before the refusal's status,
// and both before the close: the connection's teardown sends what the writer
// holds. A close that drops the queued reply fails here.
func TestARefusalCloseSendsTheRepliesAlreadyQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		adaptertest.CheckLeaks(t, b)
		srv, l := closingServer(t, adapter.Deps{Budgets: b})
		conn, peer := servedConn(t, srv, &l)

		c := testproto.NewClient(peer)
		if err := c.Send(echoOf(1, []byte("hi"))); err != nil {
			t.Fatal(err)
		}

		synctest.Wait() // the Echo's reply is the writer's, blocked on the pipe

		if err := c.Send(refuse(2)); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()

		rs, err := c.Recv()
		if err != nil || len(rs) != 1 || rs[0].ID != 1 || rs[0].Status != testproto.StatusOK {
			t.Errorf("the client read %+v, %v; want Echo 1's reply first", rs, err)
		}

		statusThenEnd(t, c, 2, testproto.StatusRefused)
		waitClosed(t, conn)
	})
}

// Conn.Close drops what the writer holds, as it did: a reply queued when a
// protocol closes the connection is not sent. Only a refusal's close, and a
// chain's bad step's, send first.
func TestCloseDropsTheRepliesQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		adaptertest.CheckLeaks(t, b)
		srv, l := closingServer(t, adapter.Deps{Budgets: b})
		conn, peer := servedConn(t, srv, &l)

		c := testproto.NewClient(peer)
		if err := c.Send(echoOf(1, []byte("hi"))); err != nil {
			t.Fatal(err)
		}

		synctest.Wait() // the Echo's reply is the writer's, blocked on the pipe
		conn.Close(errors.New("a protocol's own violation"))
		synctest.Wait()

		if rs, err := c.Recv(); err == nil || len(rs) != 0 {
			t.Errorf(
				"the client read %+v, %v after Close; want the end of the connection and no reply",
				rs,
				err,
			)
		}

		waitClosed(t, conn)
	})
}

// A header error no row names, the refusal under a table whose only row is the
// ErrDecode row, which sets CloseAfter, is answered as a decode error and the
// connection stays open: CloseAfter is read on the row that names a typed
// refusal, never on ErrDecode's (§4.7).
func TestTheDecodeRowsCloseAfterIsNotRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		adaptertest.CheckLeaks(t, b)

		only := core.NewErrorTable(testproto.StatusFault,
			core.ErrorRow{Err: core.ErrDecode, Status: testproto.StatusDecode, CloseAfter: true})
		p := edited{closing(adapter.Deps{}), func(st *core.Stages) {
			st.Errors = only
		}}
		srv, l := protoServer(t, adapter.Deps{Budgets: b}, settings.DefaultNFS(), p)
		core.Serving(srv)
		_, peer := servedConn(t, srv, &l)

		c := testproto.NewClient(peer)
		if err := c.Send(refuse(1)); err != nil {
			t.Fatal(err)
		}

		rs, err := c.Recv()
		if err != nil || len(rs) != 1 || rs[0].ID != 1 || rs[0].Status != testproto.StatusDecode {
			t.Errorf(
				"a refused header no row names was answered %+v, %v; want the decode status",
				rs,
				err,
			)
		}

		if err := c.Send(echoOf(3, nil)); err != nil {
			t.Fatal(err)
		}

		if rs, err := c.Recv(); err != nil || len(rs) != 1 || rs[0].ID != 3 {
			t.Errorf("the connection answered %+v, %v after the refusal, want it open", rs, err)
		}
	})
}

// A typed refusal that is a chain's member, not its first, is wrapped as a
// decode error: answered the decode status and the connection kept, though its
// row sets CloseAfter (§4.7).
func TestARefusedChainMemberIsAnsweredAsADecodeError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		adaptertest.CheckLeaks(t, b)
		srv, l := closingServer(t, adapter.Deps{Budgets: b})
		_, peer := servedConn(t, srv, &l)

		c := testproto.NewClient(peer)
		if err := c.Send(echoOf(1, nil), refuse(2)); err != nil {
			t.Fatal(err)
		}

		var got []testproto.Reply
		for len(got) < 2 {
			rs, err := c.Recv()
			if err != nil {
				t.Fatalf("reading the chain's replies after %+v: %v", got, err)
			}

			got = append(got, rs...)
		}

		if got[0].ID != 1 || got[0].Status != testproto.StatusOK || got[1].ID != 2 ||
			got[1].Status != testproto.StatusDecode {
			t.Errorf(
				"a chain of an Echo and a refused header was answered %+v; want OK, then decode",
				got,
			)
		}

		if err := c.Send(echoOf(3, nil)); err != nil {
			t.Fatal(err)
		}

		if rs, err := c.Recv(); err != nil || len(rs) != 1 || rs[0].ID != 3 {
			t.Errorf("the connection answered %+v, %v after the chain, want it open", rs, err)
		}
	})
}

// A typed refusal whose row does not set CloseAfter is wrapped as a decode
// error: it is answered the decode status and the connection stays open (§4.7).
func TestATypedRefusalWithoutCloseAfterIsAnsweredAsADecodeError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		adaptertest.CheckLeaks(t, b)
		d := adapter.Deps{Budgets: b}
		srv, l := protoServer(t, d, settings.DefaultNFS(), testproto.New(d).Bare())
		core.Serving(srv)
		_, peer := servedConn(t, srv, &l)

		c := testproto.NewClient(peer)
		if err := c.Send(refuse(1)); err != nil {
			t.Fatal(err)
		}

		if rs, err := c.Recv(); err != nil || len(rs) != 1 || rs[0].ID != 1 ||
			rs[0].Status != testproto.StatusDecode {
			t.Fatalf(
				"a typed refusal without CloseAfter was answered %+v, %v; want the decode status",
				rs,
				err,
			)
		}

		if err := c.Send(echoOf(2, nil)); err != nil {
			t.Fatal(err)
		}

		if rs, err := c.Recv(); err != nil || len(rs) != 1 || rs[0].ID != 2 {
			t.Errorf("the connection answered %+v, %v after the refusal, want it open", rs, err)
		}
	})
}

// refusedAndKept fails the test unless a client of p, sending a refused header,
// reads the decode status for it and then an Echo's reply: the refusal was
// wrapped as a decode error and the connection kept. It runs in a synctest
// bubble.
func refusedAndKept(t *testing.T, p core.Protocol) {
	t.Helper()

	b := budgets()
	adaptertest.CheckLeaks(t, b)
	srv, l := protoServer(t, adapter.Deps{Budgets: b}, settings.DefaultNFS(), p)
	core.Serving(srv)
	_, peer := servedConn(t, srv, &l)

	c := testproto.NewClient(peer)
	if err := c.Send(refuse(1)); err != nil {
		t.Fatal(err)
	}

	rs, err := c.Recv()
	if err != nil || len(rs) != 1 || rs[0].ID != 1 || rs[0].Status != testproto.StatusDecode {
		t.Fatalf("the refused header was answered %+v, %v; want the decode status", rs, err)
	}

	if err := c.Send(echoOf(2, nil)); err != nil {
		t.Fatal(err)
	}

	if rs, err := c.Recv(); err != nil || len(rs) != 1 || rs[0].ID != 2 {
		t.Errorf("the connection answered %+v, %v after the refusal, want it open", rs, err)
	}
}

// refusalRow is the stages' table of testproto's closing protocol with the
// refused header's row replaced by row.
func refusalRow(d adapter.Deps, row core.ErrorRow) core.Protocol {
	row.Err = testproto.ErrRefused
	tb := core.NewErrorTable(
		testproto.StatusFault,
		core.ErrorRow{Err: core.ErrDecode, Status: testproto.StatusDecode},
		row,
	)

	return edited{closing(d), func(st *core.Stages) {
		st.Errors = tb
	}}
}

// A row that sets CloseAfter but answers the fault or success is not the
// protocol's typed refusal: the error is wrapped as a decode error, answered
// the decode status, and the connection stays open (§4.7). Read as it stands,
// the fault would report a client's garbage as a bug and success would tell
// the client its request was done.
func TestACloseAfterRowAnsweringTheFaultOrSuccessIsAnsweredAsADecodeError(t *testing.T) {
	for name, status := range map[string]core.Status{
		"the fault": testproto.StatusFault,
		"success":   testproto.StatusOK,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				row := core.ErrorRow{Status: status, CloseAfter: true}
				refusedAndKept(t, refusalRow(adapter.Deps{}, row))
			})
		})
	}
}

// A row that sets CloseAfter for other versions than the header's does not
// match the refusal: it is wrapped as a decode error and the connection stays
// open (§4.7). A row looked up at another version fails here.
func TestACloseAfterRowForAnotherVersionIsAnsweredAsADecodeError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		row := core.ErrorRow{
			Status:     testproto.StatusRefused,
			CloseAfter: true,
			Versions:   &core.Range{First: 0, Last: 0},
		}
		refusedAndKept(t, refusalRow(adapter.Deps{}, row))
	})
}

// A Conn.Close while a refusal waits inline for its status's room ends the
// wait at once: the reader is released with no clock advance,
// and the refusal stops counting as running (§4.7, §6.4). A wait that does not
// follow the connection's context holds the reader for the thirty seconds.
func TestACloseEndsARefusalsWaitForItsStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		b.Reply = resources.NewWaitBudget("reply", chargeOfReply(t, 8))
		adaptertest.CheckLeaks(t, b)
		srv, l := closingServer(t, adapter.Deps{Budgets: b})
		conn, peer := servedConn(t, srv, &l)
		free := holdsRoom(t, b, 1)

		go func() {
			_, _ = peer.Write(testproto.Append(nil, refuse(1)))
		}()

		synctest.Wait() // the refusal's status waits for room

		if n := pipelineRuns(conn); n != 1 {
			t.Fatalf("%d requests count as running while the refusal waits, want 1", n)
		}

		conn.Close(errors.New("a close during the wait"))
		synctest.Wait()

		if n := pipelineRuns(conn); n != 0 {
			t.Errorf("after the close %d requests still count as running, want 0", n)
		}

		free()
		waitClosed(t, conn)
	})
}

// A typed refusal as the first member of a chain is wrapped as a decode error
// like any member's: its CloseAfter is not read, and the connection stays open
// (§4.7).
func TestARefusedFirstChainMemberIsAnsweredAsADecodeError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := budgets()
		adaptertest.CheckLeaks(t, b)
		srv, l := closingServer(t, adapter.Deps{Budgets: b})
		_, peer := servedConn(t, srv, &l)

		c := testproto.NewClient(peer)
		if err := c.Send(refuse(1), echoOf(2, nil)); err != nil {
			t.Fatal(err)
		}

		rs, err := c.Recv()
		if err != nil || len(rs) == 0 || rs[0].ID != 1 || rs[0].Status != testproto.StatusDecode {
			t.Fatalf(
				"a chain led by a refused header was answered %+v, %v; want decode for 1",
				rs,
				err,
			)
		}

		if err := c.Send(echoOf(3, nil)); err != nil {
			t.Fatal(err)
		}

		for {
			rs, err := c.Recv()
			if err != nil {
				t.Fatalf("the connection ended (%v) after the chain, want it open", err)
			}

			if len(rs) == 1 && rs[0].ID == 3 {
				return
			}
		}
	})
}

// A refusal of Unwrap or of Admit that matches a row with CloseAfter is
// answered and does not close: the bit is read for a header's Decode error
// alone (§4.7).
func TestCloseAfterIsNotReadForUnwrapOrAdmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSeam(t, testproto.New(adapter.Deps{}).WithClosingRefusals(), 1<<20)
		bad := body(s.f, testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: 1, Session: 5})
		bad[len(bad)-1] ^= 0x01
		s.serveBody(bad)

		if r := s.read(); r.ID != 1 || r.Status != testproto.StatusChecksum {
			t.Errorf("a bad checksum is answered %+v, want the checksum status", r)
		}

		s.serve(testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: 2, Session: 5, Credits: 9})

		if r := s.read(); r.ID != 2 || r.Status != testproto.StatusOverdraw {
			t.Errorf("an overdraw is answered %+v, want the overdraw status", r)
		}

		select {
		case err := <-s.closed:
			t.Errorf(
				"a refusal of Unwrap or Admit closed the connection with %v, want it kept",
				err,
			)
		default:
		}
	})
}

// A closed refusal's connection error counts under refusal, and the reason is
// one of the label's values (§10.1): a close that falls through counts as a
// protocol violation.
func TestARefusalsCloseCountsAsRefusal(t *testing.T) {
	s := newSeam(t, closing(adapter.Deps{}), 1<<20)
	s.serve(refuse(1))

	if r := s.read(); r.ID != 1 || r.Status != testproto.StatusRefused {
		t.Errorf("the refusal is answered %+v, want the refused status", r)
	}

	select {
	case err := <-s.closed:
		if got := core.CloseReason(err); got != "refusal" {
			t.Errorf("the refusal's close counts under %q, want refusal", got)
		}
	default:
		t.Error("the refusal did not close the connection")
	}
}

// A datagram's refusal keeps its wait on a goroutine of its own: the datagram
// queue's one worker is shared by every source, so a refusal waiting for pool
// room inline would stall the datagrams behind it. Two refusals sent with the
// pool full are both refused before it frees, and both are answered once it
// does (§4.7).
func TestADatagramRefusalDoesNotStallTheDatagramsBehindIt(t *testing.T) {
	m := metrics.New("v", "c")
	b := budgets()
	b.Reply = resources.NewWaitBudget("reply", 2*chargeOfReply(t, 8))
	adaptertest.CheckLeaks(t, b)
	d := adapter.Deps{Metrics: m, Budgets: b}

	srv, err := core.NewServer(d, on("127.0.0.1"), udp(closing(d), 0, "test"))
	if err != nil {
		t.Fatal(err)
	}

	stopAtEnd(t, srv)

	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	to := srv.Addrs()[udpKey("test")][0]
	one, other := datagramClient(t), datagramClient(t)
	free := holdsRoom(t, b, 2)

	sendTo(t, one, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), to.Port()), refuse(1))
	sendTo(t, other, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), to.Port()), refuse(2))
	waitsFor(t, "both refusals to be counted while the pool is full", func() bool {
		got, _ := scrape(t, m)
		return got["adapter_refusals_total{protocol="+testproto.Name+",stage=decode_header}"] == 2
	})
	free()

	for _, c := range []struct {
		pc *net.UDPConn
		id uint64
	}{{one, 1}, {other, 2}} {
		if _, rs := recvFrom(t, c.pc); len(rs) != 1 || rs[0].ID != c.id ||
			rs[0].Status != testproto.StatusRefused {
			t.Errorf("the reply to refusal %d carries %+v, want the refused status", c.id, rs)
		}
	}
}
