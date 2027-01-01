package storm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	deluge "github.com/gdm85/go-libdeluge"
	"go.uber.org/zap"
)

type fakeClient struct {
	deluge.DelugeClient
	connectErr error
	closed     bool
}

func (c *fakeClient) Connect() error { return c.connectErr }
func (c *fakeClient) Close() error   { c.closed = true; return nil }

func TestConnectionIsReusedUnlessItBroke(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		reused bool
	}{
		"success":             {nil, true},
		"refused by Deluge":   {deluge.RPCError{ExceptionType: "InvalidTorrentError"}, true},
		"refused by Storm":    {&Error{Code: http.StatusBadRequest}, true},
		"connection was lost": {io.EOF, false},
	} {
		t.Run(name, func(t *testing.T) {
			var made []*fakeClient
			pool := NewConnectionPool(zap.NewNop(), 1, time.Minute, func() deluge.DelugeClient {
				made = append(made, &fakeClient{})
				return made[len(made)-1]
			})
			defer pool.Close()
			api := &Api{pool: pool}

			for _, err := range []error{tc.err, nil} {
				rw := httptest.NewRecorder()
				api.DelugeHandler(func(deluge.DelugeClient, *http.Request) (interface{}, error) {
					return nil, err
				})(rw, httptest.NewRequest(http.MethodGet, "/", nil))
				if ok := rw.Code == http.StatusNoContent; ok != (err == nil) {
					t.Fatalf("%v was answered with %d", err, rw.Code)
				}
			}

			if reused := len(made) == 1; reused != tc.reused {
				t.Errorf("reused = %v, want %v", reused, tc.reused)
			}
			if made[0].closed == tc.reused {
				t.Errorf("closed = %v, want %v", made[0].closed, !tc.reused)
			}
		})
	}
}

func TestIdleConnectionsGoWithABrokenOne(t *testing.T) {
	var made []*fakeClient
	pool := NewConnectionPool(zap.NewNop(), 2, time.Minute, func() deluge.DelugeClient {
		made = append(made, &fakeClient{})
		return made[len(made)-1]
	})
	defer pool.Close()

	broken, _ := pool.Get(context.Background())
	idle, _ := pool.Get(context.Background())
	pool.Put(idle)
	pool.Drop(broken)

	conn, err := pool.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if conn == idle || !idle.(*fakeClient).closed {
		t.Error("an idle connection from before the break was kept")
	}
}

type viewClient struct {
	fakeClient
	freeSpaceErr error
}

func (c *viewClient) TorrentsStatus(deluge.TorrentState, []string) (map[string]*deluge.TorrentStatus, error) {
	return nil, nil
}
func (c *viewClient) GetSessionStatus() (*deluge.SessionStatus, error) { return nil, nil }
func (c *viewClient) GetFreeSpace(string) (int64, error)               { return 0, c.freeSpaceErr }

func TestViewFailsOnlyWhenTheConnectionBroke(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		fails bool
	}{
		"free space is known":                      {nil, false},
		"Deluge can't tell the free space":         {deluge.RPCError{ExceptionType: "InvalidPathError"}, false},
		"connection was lost asking for the space": {io.EOF, true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := httpViewUpdate(&viewClient{freeSpaceErr: tc.err}, httptest.NewRequest(http.MethodGet, "/", nil))
			if (err != nil) != tc.fails {
				t.Errorf("err = %v, want failure %v", err, tc.fails)
			}
		})
	}
}

func TestWaitersAreAnsweredWhenConnectionsBreak(t *testing.T) {
	for name, connectErr := range map[string]error{"Deluge is back": nil, "Deluge is down": errors.New("refused")} {
		t.Run(name, func(t *testing.T) {
			next := &fakeClient{}
			pool := NewConnectionPool(zap.NewNop(), 1, time.Minute, func() deluge.DelugeClient { return next })
			defer pool.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			broken, err := pool.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}

			const waiters = 3
			answers := make(chan error, waiters)
			for i := 0; i < waiters; i++ {
				go func() {
					conn, err := pool.Get(ctx)
					if err == nil {
						if conn == broken {
							err = errors.New("the broken connection")
						}
						pool.Put(conn)
					}
					answers <- err
				}()
			}
			time.Sleep(50 * time.Millisecond)
			if len(answers) > 0 {
				t.Fatal("a waiter was answered while the only connection was in use")
			}

			next = &fakeClient{connectErr: connectErr}
			pool.Drop(broken)
			for i := 0; i < waiters; i++ {
				if err := <-answers; errors.Is(err, context.DeadlineExceeded) || (err == nil) != (connectErr == nil) {
					t.Errorf("a waiter got %v", err)
				}
			}
		})
	}
}
