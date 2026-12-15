package sink

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/spf13/cast"
	"github.com/stretchr/testify/require"

	"github.com/sunhailin-Leo/data-pipeline-go/pkg/config"
	"github.com/sunhailin-Leo/data-pipeline-go/pkg/logger"
	"github.com/sunhailin-Leo/data-pipeline-go/pkg/middlewares"
	"github.com/sunhailin-Leo/data-pipeline-go/pkg/models"
	"github.com/sunhailin-Leo/data-pipeline-go/pkg/sink"
	"github.com/sunhailin-Leo/data-pipeline-go/pkg/testutil"
)

func initLogger() {
	logger.NewZapLogger()
}

func TestNewClickhouseSink(t *testing.T) {
	testutil.SkipIfNotIntegration(t)

	initLogger()

	clickhouseAddr := testutil.GetEnvOrDefault(testutil.EnvClickhouseAddr, "localhost:9000")
	clickhouseUser := testutil.GetEnvOrDefault(testutil.EnvClickhouseUser, "default")
	clickhousePass := testutil.GetEnvOrDefault(testutil.EnvClickhousePass, "testpass")
	clickhouseDB := testutil.GetEnvOrDefault(testutil.EnvClickhouseDB, "integration_test")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	reader, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{clickhouseAddr},
		Auth: clickhouse.Auth{Database: clickhouseDB, Username: clickhouseUser, Password: clickhousePass},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	require.NoError(t, reader.Ping(ctx))
	table := "test_clickhouse_sink_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if dropErr := reader.Exec(cleanupCtx, "DROP TABLE IF EXISTS "+table); dropErr != nil {
			t.Errorf("drop integration table: %v", dropErr)
		}
	})

	base := sink.BaseSink{
		Metrics:       middlewares.NewMetrics("data_tunnel"),
		StreamName:    "",
		SinkAliasName: "Clickhouse-1",
		ChanSize:      100,
	}
	testClickhouseConfig := config.ClickhouseSinkConfig{
		Address:           clickhouseAddr,
		Username:          clickhouseUser,
		Password:          clickhousePass,
		Database:          clickhouseDB,
		TableName:         table,
		IsAutoCreateTable: true,
		Columns: []config.ClickhouseTableColumn{
			{Name: "col1", Type: "Int32"},
			{Name: "col2", Type: "Float32"},
			{Name: "col3", Type: "String"},
		},
		Engine:   "MergeTree",
		OrderBy:  []string{"col1"},
		BulkSize: 5,
	}

	ckClient := NewClickhouseSink(base, &testClickhouseConfig)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		ckClient.WriteData()
	}()

	c := ckClient.GetFromTransformChan()
	wantIDs := make([]int32, 0, 19)
	for i := 1; i <= 19; i++ {
		wantIDs = append(wantIDs, int32(i))
		row := &models.TransformOutput{
			SourceOutput: &models.SourceOutput{},
			Data: []any{
				i,
				cast.ToFloat32(i),
				cast.ToString(i),
			},
			SinkName: "clickhouse-1",
		}
		select {
		case c <- row:
		case <-ctx.Done():
			t.Fatalf("enqueue ClickHouse row %d: %v", i, ctx.Err())
		}
	}

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		ckClient.CloseSink()
	}()
	select {
	case <-closeDone:
	case <-ctx.Done():
		t.Fatalf("close ClickHouse sink: %v", ctx.Err())
	}

	// Query through a separate connection, after CloseSink has returned.
	rows, err := reader.Query(ctx, "SELECT col1 FROM "+table+" ORDER BY col1")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var gotIDs []int32
	for rows.Next() {
		var id int32
		require.NoError(t, rows.Scan(&id))
		gotIDs = append(gotIDs, id)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	select {
	case <-writerDone:
	case <-ctx.Done():
		t.Errorf("ClickHouse writer did not exit after close: %v", ctx.Err())
	}
	require.Equal(t, wantIDs, gotIDs, "all rows, including the final partial batch, must persist exactly once")
}
