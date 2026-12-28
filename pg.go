package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Connection pool tuning. These are deliberately modest: this is one small API
// server, not a data warehouse.
const (
	dbMaxConns           = 10
	dbMinConns           = 1
	dbConnectTimeout     = 5 * time.Second
	dbMaxConnLifetime    = 30 * time.Minute
	dbMaxConnIdleTime    = 5 * time.Minute
	dbStatementTimeoutMS = 5000
)

// NewPool builds the shared connection pool. It fails when the database cannot
// be reached, so the server refuses to start rather than accepting requests it
// cannot serve.
//
// The returned error may quote the connection string, because that is what the
// driver received. Callers MUST pass it through ScrubSecrets (with
// cfg.DatabaseURL) before logging it.
//
// Every connection gets a statement_timeout, so one slow query cannot pin a
// request (or a pool slot) forever.
func NewPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("could not parse DATABASE_URL: %w", err)
	}

	cfg.MaxConns = dbMaxConns
	cfg.MinConns = dbMinConns
	cfg.MaxConnLifetime = dbMaxConnLifetime
	cfg.MaxConnIdleTime = dbMaxConnIdleTime
	cfg.ConnConfig.ConnectTimeout = dbConnectTimeout

	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = strconv.Itoa(dbStatementTimeoutMS)

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// DatabaseTarget describes where a DATABASE_URL points, WITHOUT the user name
// and WITHOUT the password: "127.0.0.1:5432/chapa_payments". This is the only
// form that may ever reach a log.
func DatabaseTarget(databaseURL string) string {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return "(unparsable DATABASE_URL)"
	}
	host := u.Host
	if host == "" {
		return "(no host in DATABASE_URL)"
	}
	db := strings.TrimPrefix(u.Path, "/")
	if db == "" {
		return host
	}
	return host + "/" + db
}

// ScrubSecrets removes anything secret from a message before it is logged.
//
// Two passes, because one is not enough in practice:
//  1. a generic pass that blanks the userinfo of ANY scheme://user:pass@host
//     pattern, whatever the driver chose to quote back at us;
//  2. a targeted pass that replaces each secret we know about (the whole URL,
//     and the password inside it) with ***.
//
// Never build a log line from a DATABASE_URL or a driver error without this.
func ScrubSecrets(message string, secrets ...string) string {
	message = scrubURLUserinfo(message)
	for _, s := range secrets {
		if s == "" {
			continue
		}
		message = strings.ReplaceAll(message, s, "***")
		if pw := urlPassword(s); pw != "" {
			message = strings.ReplaceAll(message, pw, "***")
		}
	}
	return message
}

// scrubURLUserinfo blanks the "user:password@" part of every
// scheme://user:password@host occurrence in s. It walks the string instead of
// using a regexp so that it cannot accidentally consume past the first space or
// quote, and it always advances, so it terminates.
func scrubURLUserinfo(s string) string {
	var b strings.Builder
	rest := s
	for {
		i := strings.Index(rest, "://")
		if i < 0 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:i+3])
		rest = rest[i+3:]

		// The userinfo ends at the first '@' that appears before any character
		// that could not be part of it.
		limit := len(rest)
		if k := strings.IndexAny(rest, " \t\n\r\"'"); k >= 0 && k < limit {
			limit = k
		}
		if at := strings.IndexByte(rest, '@'); at >= 0 && at < limit {
			b.WriteString("***")
			rest = rest[at:] // keep the '@' itself
		}
	}
}

// urlPassword extracts the password from a connection URL, or "" when there is
// none. It is used to make sure a bare password can never leak on its own.
func urlPassword(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return ""
	}
	pw, _ := u.User.Password()
	return pw
}

// isUniqueViolation reports whether err is PostgreSQL's unique_violation
// (SQLSTATE 23505). That is the error a duplicate reference produces now that
// both tables have their reference as PRIMARY KEY.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

// errNotFound marks "there is no such row". It is WRAPPED by the functions
// below rather than returned bare, so the message still names the reference
// ("payment ref-1 not found") while errors.Is(err, errNotFound) can tell a
// missing record apart from a database failure - the two must not be answered
// with the same status code.
var errNotFound = errors.New("not found")

// The functions below reproduce the EXACT error strings the old JSON stores
// returned. Handlers wrap these in their 404/409 replies, and those replies must
// not change just because the storage did.

func errPaymentExists(reference string) error {
	return fmt.Errorf("payment %s already exists", reference)
}

func errPaymentNotFound(reference string) error {
	return fmt.Errorf("payment %s %w", reference, errNotFound)
}

func errPayoutExists(reference string) error {
	return fmt.Errorf("payout %s already exists", reference)
}

func errPayoutNotFound(reference string) error {
	return fmt.Errorf("payout %s %w", reference, errNotFound)
}

func errPayoutTwiceInBatch(reference string) error {
	return fmt.Errorf("payout %s appears twice in the same batch", reference)
}
