package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

const redirectTestURL = "/?product=firefox-latest&os=win64&lang=en-US"

func TestHandlersDatabaseTimeout(t *testing.T) {
	const timeout = 20 * time.Millisecond
	tests := []struct {
		name    string
		url     string
		handler func(*DB) http.Handler
		body    string
	}{
		{"health", "/", func(db *DB) http.Handler {
			return &HealthHandler{db: db, DatabaseTimeout: timeout}
		}, `{"db":false,"healthy":false}`},
		{"redirect", redirectTestURL, func(db *DB) http.Handler {
			return &BouncerHandler{db: db, DatabaseTimeout: timeout}
		}, "Internal Server Error.\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := openTimeoutTestDB(t, nil)
				holdOnlyConnection(t, db)
				req := httptest.NewRequest(http.MethodGet, tt.url, nil)
				start := time.Now()
				response := startTimeoutTestRequest(tt.handler(db), req)
				synctest.Wait()
				assert.EqualValues(t, 1, db.Stats().WaitCount, "handler should wait for the held connection")

				w := awaitTimeoutTestResponse(t, response)
				assert.Equal(t, timeout, time.Since(start))
				assert.Equal(t, http.StatusInternalServerError, w.Code)
				assert.Equal(t, tt.body, w.Body.String())
			})
		})
	}
}

func TestBouncerHandlerDatabaseRequestCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := openTimeoutTestDB(t, nil)
		holdOnlyConnection(t, db)
		h := &BouncerHandler{db: db, DatabaseTimeout: time.Minute}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, redirectTestURL, nil)
		response := startTimeoutTestRequest(h, req)
		synctest.Wait()
		assert.EqualValues(t, 1, db.Stats().WaitCount, "redirect should wait for the held connection")

		cancel()
		w := awaitTimeoutTestResponse(t, response)
		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})
}

func TestBouncerHandlerSharesDatabaseDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 100 * time.Millisecond
		deadline := time.Now().Add(timeout)
		results := [][]driver.Value{
			{"Firefox"},              // AliasFor
			{"1"},                    // OSID
			{"1", int64(0)},          // ProductForLanguage
			{"1", "/download/:lang"}, // Location
		}
		var deadlines []time.Time
		db := openTimeoutTestDB(t, func(ctx context.Context) (driver.Rows, error) {
			queryDeadline, _ := ctx.Deadline()
			index := len(deadlines)
			if index >= len(results) {
				return nil, errors.New("unexpected redirect lookup")
			}
			deadlines = append(deadlines, queryDeadline)
			// Advance the clock so a timeout recreated for the next lookup would have a later deadline.
			time.Sleep(time.Millisecond)
			return &timeoutTestRows{values: results[index]}, nil
		})
		h := &BouncerHandler{db: db, DatabaseTimeout: timeout, PinnedBaseURLHttp: "downloads.example"}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, redirectTestURL, nil))

		assert.Equal(t, http.StatusFound, w.Code)
		assert.Equal(t, "http://downloads.example/download/en-US", w.Header().Get("Location"))
		assert.Equal(t, []time.Time{deadline, deadline, deadline, deadline}, deadlines)
	})
}

func holdOnlyConnection(t *testing.T, db *DB) {
	t.Helper()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatalf("hold database connection: %v", err)
	}
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
}

func startTimeoutTestRequest(h http.Handler, req *http.Request) <-chan *httptest.ResponseRecorder {
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		response <- w
	}()
	return response
}

func awaitTimeoutTestResponse(t *testing.T, response <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case w := <-response:
		return w
	case <-time.After(time.Second):
		t.Fatal("handler did not return while the database connection was held")
		return nil
	}
}

func openTimeoutTestDB(t *testing.T, query func(context.Context) (driver.Rows, error)) *DB {
	t.Helper()
	db := sql.OpenDB(timeoutTestDriver{query: query})
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	return &DB{DB: db}
}

type timeoutTestDriver struct {
	query func(context.Context) (driver.Rows, error)
}

func (d timeoutTestDriver) Driver() driver.Driver { return d }

func (d timeoutTestDriver) Connect(context.Context) (driver.Conn, error) { return d.Open("") }

func (d timeoutTestDriver) Open(string) (driver.Conn, error) {
	return &timeoutTestConn{query: d.query}, nil
}

type timeoutTestConn struct {
	query func(context.Context) (driver.Rows, error)
}

func (*timeoutTestConn) Close() error { return nil }

func (*timeoutTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepared statement")
}

func (*timeoutTestConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}

func (c *timeoutTestConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.query == nil {
		return nil, errors.New("unexpected database query")
	}
	return c.query(ctx)
}

type timeoutTestRows struct {
	values []driver.Value
}

func (r *timeoutTestRows) Columns() []string { return []string{"first", "second"}[:len(r.values)] }

func (*timeoutTestRows) Close() error { return nil }

func (r *timeoutTestRows) Next(dest []driver.Value) error {
	if r.values == nil {
		return io.EOF
	}
	copy(dest, r.values)
	r.values = nil
	return nil
}
