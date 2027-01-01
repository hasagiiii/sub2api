//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type statusTestChunks struct{ SupportDocChunkRepository }

func (statusTestChunks) CountAll(context.Context) (int, error) { return 37, nil }
func (statusTestChunks) DeleteOrphans(context.Context, string, []string) (int, error) {
	return 0, nil
}

func TestSupportDocIndexProgress(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery("SELECT pg_try_advisory_lock").WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	mock.ExpectQuery("SELECT EXISTS").WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	mock.ExpectExec("SELECT pg_advisory_unlock").WillReturnResult(sqlmock.NewResult(0, 1))

	repo := newMockSettingRepo()
	settings := &SettingService{settingRepo: repo}
	pipeline := NewSupportDocPipeline(settings, nil, statusTestChunks{}, db)
	require.NoError(t, settings.SetSupportDocIndexStatus(ctx, SupportDocIndexStatus{State: SupportDocIndexStateCompleted}))
	// Read at the start of each local request, before the pipeline can advance.
	snapshots := make(chan SupportDocIndexStatus, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, err := settings.GetSupportDocIndexStatus(ctx)
		if err == nil && r.URL.Path == "/" {
			st, err = pipeline.RunningStatus(ctx, st)
		}
		if err != nil {
			t.Error(err)
		}
		snapshots <- st
		switch r.URL.Path {
		case "/":
			_, _ = fmt.Fprint(w, `<main><a href="/bad">bad</a><a href="/last">last</a></main>`)
		default: // Both links fail, regardless of discovery order.
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	require.NoError(t, repo.Set(ctx, SettingKeySupportChatRAGDocURL, server.URL+"/"))
	require.NoError(t, repo.Set(ctx, SettingKeySupportChatRAGDocDepth, "1"))
	started := pipeline.RunAsync()
	read := func() SupportDocIndexStatus {
		t.Helper()
		select {
		case st := <-snapshots:
			require.True(t, started.Equal(st.StartedAt))
			require.Equal(t, SupportDocIndexStateRunning, st.State)
			return st
		case <-time.After(3 * time.Second):
			t.Fatal("missing document request")
			return SupportDocIndexStatus{}
		}
	}
	first := read()
	require.Zero(t, first.PagesVisited)
	require.Equal(t, 37, first.ChunksTotal)
	require.Equal(t, 1, read().PagesVisited)
	last := read()
	require.Equal(t, 2, last.PagesVisited)
	require.Len(t, last.Errors, 1)
	require.Contains(t, last.Errors[0].Message, "404")
	require.Eventually(t, func() bool {
		pipeline.mu.Lock()
		defer pipeline.mu.Unlock()
		return !pipeline.running
	}, 3*time.Second, time.Millisecond)
	final, err := settings.GetSupportDocIndexStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, SupportDocIndexStateCompleted, final.State)
	require.True(t, started.Equal(final.StartedAt))
	require.False(t, final.LastRunAt.IsZero())
	require.Equal(t, 3, final.PagesVisited)
	require.Equal(t, 37, final.ChunksTotal)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSupportDocIndexStatusRead(t *testing.T) {
	ctx := context.Background()
	repo := newMockSettingRepo()
	settings := &SettingService{settingRepo: repo}
	st, err := settings.GetSupportDocIndexStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, SupportDocIndexStateIdle, st.State)
	require.NoError(t, repo.Set(ctx, SettingKeySupportChatRAGDocIndexStatus, "{"))
	_, err = settings.GetSupportDocIndexStatus(ctx)
	require.Error(t, err)

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	pipeline := NewSupportDocPipeline(settings, nil, statusTestChunks{}, db)
	running := SupportDocIndexStatus{State: SupportDocIndexStateRunning, StartedAt: time.Now()}
	for _, state := range []string{SupportDocIndexStateRunning, SupportDocIndexStateCompleted} {
		mock.ExpectQuery("SELECT EXISTS").WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(false))
		latest := running
		latest.State = state
		require.NoError(t, settings.SetSupportDocIndexStatus(ctx, latest))
		st, err := pipeline.RunningStatus(ctx, running)
		require.NoError(t, err)
		if state == SupportDocIndexStateRunning {
			require.Equal(t, SupportDocIndexStateFailed, st.State)
			require.NotEmpty(t, st.Errors)
		} else {
			require.Equal(t, state, st.State)
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
