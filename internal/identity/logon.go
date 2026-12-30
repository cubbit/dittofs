package identity

import (
	"context"
	"log/slog"
	"net/netip"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// LogonSink receives one LogonEvent per sign-in attempt (RFC 18 §3.1), and
// the keyless setups' folded (§3.6), with the method shape of RFC 25's logon
// stream. It must not block the sign-in.
type LogonSink interface {
	Logon(ctx context.Context, e *LogonEvent)
}

// LogonEvent is one sign-in attempt, or a minute's keyless setups folded into
// one, as RFC 25 §4.2's logon fields name it. It never carries the credential:
// no response, ticket, hash or key.
type LogonEvent struct {
	Time      time.Time
	Outcome   string // ok, or why the attempt failed: throttled when refused unchecked; anonymous or guest for a session set up with no credential; refused for one refused after its ok
	Mechanism string // ntlm or kerberos; none for a setup refused before one was agreed on
	Protocol  string // the file protocol the attempt arrived over
	Name      string // the user name as presented; a refused setup's as SignIn answered it
	Principal entity.PrincipalID
	Client    netip.Addr // the zero Addr in a setup's event folded over every client
	Count     int        // the setups a folded summary stands for; 0 in an event of one attempt
}

// LogLines is a LogonSink writing each event as one Info line on l, without
// the name as presented, which RFC 25 §5.4 keeps out of every log line.
//
// ponytail: logon events are log lines, so the presented name of a failed
// attempt is recorded nowhere. Replace it with RFC 25's logon stream, whose
// records carry the name and are read only with the right to read the audit,
// when that sink lands.
func LogLines(l *slog.Logger) LogonSink { return logLines{l} }

type logLines struct{ l *slog.Logger }

func (s logLines) Logon(ctx context.Context, e *LogonEvent) {
	attrs := []slog.Attr{
		slog.Time("at", e.Time),
		slog.String("outcome", e.Outcome),
		slog.String("mechanism", e.Mechanism),
		slog.String("protocol", e.Protocol),
	}
	if e.Client.IsValid() {
		attrs = append(attrs, slog.String("client", e.Client.String()))
	}
	if e.Count > 0 {
		attrs = append(attrs, slog.Int("count", e.Count))
	}
	if e.Principal != (entity.PrincipalID{}) {
		attrs = append(attrs, slog.String("principal", e.Principal.String()))
	}
	s.l.LogAttrs(ctx, slog.LevelInfo, "identity: logon", attrs...)
}
