package server

import (
	"context"
	"database/sql"
	"errors"
	"expvar"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	client "github.com/machbase/neo-client/v2"
	"github.com/machbase/neo-server/v8/jsh/viz"
	"github.com/machbase/neo-server/v8/mods"
	"github.com/machbase/neo-server/v8/mods/logging"
	"github.com/machbase/neo-server/v8/mods/tql"
	"github.com/machbase/neo-server/v8/mods/util"
	"github.com/machbase/neo-server/v8/mods/util/metric"
	"github.com/machbase/neo-server/v8/mods/util/metric/input"
	"github.com/machbase/neo-server/v8/spi"
	"github.com/machbase/neo-server/v8/spi/mach"
	mach_native "github.com/machbase/neo-server/v8/spi/mach/native"
)

var statzLog logging.Log

func startServerMetrics(s *Server) {
	if statzLog == nil {
		statzLog = logging.GetLog("statz")
	}

	startStatzWorker()

	spi.StartMetrics()
	spi.AddInput(&input.Runtime{})
	spi.AddInput(&input.Netstat{})
	spi.AddInputFunc(collectSysStatz)
	spi.AddInputFunc(collectDefaultPoolStatz)
	spi.AddInputFunc(collectMqttStatz(s))
	spi.AddInputFunc(collectPgWireStatz(s))
	spi.AddInputFunc(collectTqlCacheStatz)
	spi.AddOutputFunc(storeStatz)
	util.AddShutdownHook(func() { stopServerMetrics() })

	spi.SetMetricsDestTable(s.Config.StatzOut)
}

func stopServerMetrics() {
	spi.StopMetrics()
	stopStatzWorker()
}

const (
	statzQueueCapacity  = 2048
	statzBatchLimit     = 100
	statzFlushInterval  = 200 * time.Millisecond
	statzConnectTimeout = 5 * time.Second
)

var (
	statzWorkerMu    sync.Mutex
	statzQueue       chan []statzRecord
	statzStopC       chan struct{}
	statzDoneC       chan struct{}
	statzStoreExists atomic.Bool
	statzTableInitMu sync.Mutex
	statzCleanupLast atomic.Int64
	statzMaxLifetime = (24 * 8) * time.Hour // keep statz for 8 days
)

// connectStatz bounds only the pool checkout. The returned connection is used
// with a deadline-free context on purpose: a deadline firing mid-statement
// aborts the wire protocol and leaves the pooled connection desynchronized for
// whoever checks it out next.
func connectStatz() (*sql.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), statzConnectTimeout)
	defer cancel()
	return spi.Connect(ctx, "sys")
}

const statzCleanupInterval = 15 * time.Minute

type statzRecord struct {
	Name  string
	Time  int64
	Value float64
}

func startStatzWorker() {
	statzWorkerMu.Lock()
	defer statzWorkerMu.Unlock()
	if statzQueue != nil {
		return
	}
	statzQueue = make(chan []statzRecord, statzQueueCapacity)
	statzStopC = make(chan struct{})
	statzDoneC = make(chan struct{})
	go statzWorkerLoop(statzQueue, statzStopC, statzDoneC)
}

func stopStatzWorker() {
	statzWorkerMu.Lock()
	if statzQueue == nil {
		statzWorkerMu.Unlock()
		return
	}
	stopC := statzStopC
	doneC := statzDoneC
	statzQueue = nil
	statzStopC = nil
	statzDoneC = nil
	statzWorkerMu.Unlock()

	close(stopC)
	<-doneC
}

func statzWorkerLoop(queue <-chan []statzRecord, stopC <-chan struct{}, doneC chan<- struct{}) {
	defer close(doneC)
	ticker := time.NewTicker(statzFlushInterval)
	defer ticker.Stop()

	var batch []statzRecord

	flush := func() {
		if len(batch) == 0 {
			return
		}
		records := batch
		batch = nil
		flushStatzBatch(records)
	}

	for {
		select {
		case <-stopC:
			for {
				select {
				case recs := <-queue:
					batch = append(batch, recs...)
				default:
					flush()
					return
				}
			}
		case recs := <-queue:
			batch = append(batch, recs...)
			if len(batch) >= statzBatchLimit {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func ensureStatzTable(ctx context.Context, conn *sql.Conn) error {
	if statzStoreExists.Load() {
		return nil
	}
	statzTableInitMu.Lock()
	defer statzTableInitMu.Unlock()
	if statzStoreExists.Load() {
		return nil
	}
	// A probe of a missing table leaves a PREPARE error in the engine trace.
	// Both definitions are idempotent, including recovery between the two DDLs.
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS _NEO_STATZ (
			NAME varchar(100) NOT NULL,
			TIME datetime NOT NULL,
			VALUE double NOT NULL
		)`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx,
		"CREATE UNIQUE INDEX IF NOT EXISTS _NEO_STATZ_UK ON _NEO_STATZ(NAME, TIME)"); err != nil {
		return err
	}
	statzStoreExists.Store(true)
	return nil
}

func flushStatzBatch(records []statzRecord) {
	if len(records) == 0 {
		return
	}
	ctx := context.Background()

	conn, err := connectStatz()
	if err != nil {
		if statzLog != nil {
			statzLog.Errorf("failed to connect to machbase for statz: %v", err)
		}
		return
	}
	defer conn.Close()

	if err := ensureStatzTable(ctx, conn); err != nil {
		if statzLog != nil {
			statzLog.Errorf("failed to ensure _NEO_STATZ table: %v", err)
		}
		return
	}

	if err := client.TxConn(ctx, conn, func(tx *sql.Tx) error {
		for _, m := range records {
			result, err := tx.ExecContext(ctx,
				"INSERT INTO _NEO_STATZ (NAME, TIME, VALUE) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE SET VALUE = ?",
				m.Name, m.Time, m.Value, m.Value)
			if err != nil {
				return err
			}
			if rowsAffected, _ := result.RowsAffected(); rowsAffected == 0 {
				if statzLog != nil {
					statzLog.Warnf("metrics writing: no rows affected for %v", m)
				}
			}
		}
		return nil
	}); err != nil {
		if statzLog != nil {
			statzLog.Errorf("metrics batch transaction (records=%d): %v", len(records), err)
		}
		return
	}

	now := time.Now()
	lastCleanup := statzCleanupLast.Load()
	if now.UnixNano()-lastCleanup >= statzCleanupInterval.Nanoseconds() && statzCleanupLast.CompareAndSwap(lastCleanup, now.UnixNano()) {
		if result, err := conn.ExecContext(ctx, "DELETE FROM _NEO_STATZ WHERE TIME < ?", now.Add(-statzMaxLifetime).UnixNano()); err != nil {
			if statzLog != nil {
				statzLog.Errorf("metrics cleanup: %v", err)
			}
		} else {
			rowsAffected, _ := result.RowsAffected()
			if rowsAffected > 0 && statzLog != nil {
				statzLog.Tracef("metrics %d rows purged", rowsAffected)
			}
		}
	}
}

func extractStatzRecords(pd metric.Product) []statzRecord {
	if pd.SeriesID != spi.SERIES_ID_FINEST {
		return nil
	}
	switch p := pd.Value.(type) {
	case *metric.CounterValue:
		if p.Samples == 0 {
			return nil
		}
		return []statzRecord{{
			Name:  fmt.Sprintf("%s", pd.Name),
			Time:  pd.Time.UnixNano(),
			Value: p.Value,
		}}
	case *metric.GaugeValue:
		if p.Samples == 0 {
			return nil
		}
		return []statzRecord{{
			Name:  fmt.Sprintf("%s", pd.Name),
			Time:  pd.Time.UnixNano(),
			Value: p.Value,
		}}
	case *metric.MeterValue:
		if p.Samples == 0 {
			return nil
		}
		return []statzRecord{
			{
				Name:  fmt.Sprintf("%s:min", pd.Name),
				Time:  pd.Time.UnixNano(),
				Value: p.Min,
			},
			{
				Name:  fmt.Sprintf("%s:max", pd.Name),
				Time:  pd.Time.UnixNano(),
				Value: p.Max,
			},
			{
				Name:  fmt.Sprintf("%s:avg", pd.Name),
				Time:  pd.Time.UnixNano(),
				Value: p.Sum / float64(p.Samples),
			},
		}
	case *metric.HistogramValue:
		if p.Samples == 0 {
			return nil
		}
		result := make([]statzRecord, 0, 1+len(p.P))
		result = append(result, statzRecord{
			Name:  fmt.Sprintf("%s", pd.Name),
			Time:  pd.Time.UnixNano(),
			Value: float64(p.Samples),
		})
		for i, x := range p.P {
			pct := fmt.Sprintf("%d", int(x*1000))
			if pct[len(pct)-1] == '0' {
				pct = pct[:len(pct)-1]
			}
			result = append(result, statzRecord{
				Name:  fmt.Sprintf("%s:p%s", pd.Name, pct),
				Time:  pd.Time.UnixNano(),
				Value: p.Values[i],
			})
		}
		return result
	case *metric.OdometerValue:
		if p.Samples == 0 {
			return nil
		}
		return []statzRecord{{
			Name:  fmt.Sprintf("%s", pd.Name),
			Time:  pd.Time.UnixNano(),
			Value: p.Diff(),
		}}
	default:
		if statzLog != nil {
			statzLog.Errorf("metrics unknown type: %T", p)
		}
		return nil
	}
}

func storeStatz(pd metric.Product) error {
	records := extractStatzRecords(pd)
	if len(records) == 0 {
		return nil
	}

	statzWorkerMu.Lock()
	q := statzQueue
	statzWorkerMu.Unlock()

	if q == nil {
		return nil
	}

	select {
	case q <- records:
	default:
		if statzLog != nil {
			statzLog.Warnf("statz queue is full, dropping %d records", len(records))
		}
	}
	return nil
}

func collectSysStatz(g *metric.Gather) error {
	ctx := context.Background()
	conn, err := connectStatz()
	if err != nil {
		statzLog.Error("failed to connect to machbase: %v", err)
		return err
	}
	defer conn.Close()
	if value, err := queryRowInt64(ctx, conn, "select sum(usage) from v$sysmem"); err != nil {
		return err
	} else {
		g.Add("sys:sysmem", float64(value), metric.GaugeType(metric.UnitBytes))
	}
	if value, err := queryRowInt64(ctx, conn, "select value from v$sysstat where name=?", "APPEND_OPEN"); err != nil {
		return err
	} else {
		g.Add("sys:append:open", float64(value), metric.OdometerType(metric.UnitShort))
	}
	if value, err := queryRowInt64(ctx, conn, "select value from v$sysstat where name=?", "APPEND_CLOSE"); err != nil {
		return err
	} else {
		g.Add("sys:append:close", float64(value), metric.OdometerType(metric.UnitShort))
	}
	if value, err := queryRowInt64(ctx, conn, "select value from v$sysstat where name=?", "APPEND_DATA_SUCCESS"); err != nil {
		return err
	} else {
		g.Add("sys:append:data:success", float64(value), metric.OdometerType(metric.UnitShort))
	}
	if value, err := queryRowInt64(ctx, conn, "select value from v$sysstat where name=?", "APPEND_DATA_FAILURE"); err != nil {
		return err
	} else {
		g.Add("sys:append:data:failure", float64(value), metric.OdometerType(metric.UnitShort))
	}
	if value, err := queryRowInt64(ctx, conn, "select count(*) from v$session where closed = 0"); err != nil {
		return err
	} else {
		g.Add("sys:session:count", float64(value), metric.GaugeType(metric.UnitShort))
	}
	if err := addExecuteStatz(ctx, conn, g); err != nil {
		return err
	}
	if err := addRollupGapMetric(ctx, conn, g); err != nil {
		return err
	}
	return nil
}

func collectDefaultPoolStatz(g *metric.Gather) error {
	db, err := spi.DefaultPool()
	if err != nil {
		statzLog.Trace("default pool is unavailable: %v", err)
		return nil
	}
	addDefaultPoolStatz(g, db.Stats())
	return nil
}

func addDefaultPoolStatz(g *metric.Gather, stat sql.DBStats) {
	g.Add("sys:pool:max_open", float64(stat.MaxOpenConnections), metric.GaugeType(metric.UnitShort))
	g.Add("sys:pool:open", float64(stat.OpenConnections), metric.GaugeType(metric.UnitShort))
	g.Add("sys:pool:in_use", float64(stat.InUse), metric.GaugeType(metric.UnitShort))
	g.Add("sys:pool:idle", float64(stat.Idle), metric.GaugeType(metric.UnitShort))
	g.Add("sys:pool:wait_count", float64(stat.WaitCount), metric.OdometerType(metric.UnitShort))
	g.Add("sys:pool:wait_duration", float64(stat.WaitDuration.Nanoseconds()), metric.OdometerType(metric.UnitDuration))
	g.Add("sys:pool:max_idle_closed", float64(stat.MaxIdleClosed), metric.OdometerType(metric.UnitShort))
	g.Add("sys:pool:max_idletime_closed", float64(stat.MaxIdleTimeClosed), metric.OdometerType(metric.UnitShort))
	g.Add("sys:pool:max_lifetime_closed", float64(stat.MaxLifetimeClosed), metric.OdometerType(metric.UnitShort))
}

func addExecuteStatz(ctx context.Context, conn *sql.Conn, g *metric.Gather) error {
	var count int64
	var max, avg float64
	row := conn.QueryRowContext(ctx, "select avg(max_msec), max(max_msec) from v$sestime")
	if err := row.Err(); err != nil {
		statzLog.Error("failed to query machbase: %v", err)
		return err
	}
	if err := row.Scan(&avg, &max); err != nil {
		statzLog.Error("failed to scan machbase: %v", err)
		return err
	}
	row = conn.QueryRowContext(ctx, "select count from v$systime where name=?", "EXECUTE")
	if err := row.Err(); err != nil {
		statzLog.Error("failed to query machbase: %v", err)
		return err
	}
	if err := row.Scan(&count); err != nil {
		statzLog.Error("failed to scan machbase: %v", err)
		return err
	}
	g.Add("sys:execute:count", float64(count), metric.OdometerType(metric.UnitShort))
	g.Add("sys:execute:time:max", float64(time.Duration(max*float64(time.Millisecond))), metric.GaugeType(metric.UnitDuration))
	g.Add("sys:execute:time:avg", float64(time.Duration(avg*float64(time.Millisecond))), metric.GaugeType(metric.UnitDuration))
	return nil
}

func addRollupGapMetric(ctx context.Context, conn *sql.Conn, g *metric.Gather) error {
	const sqlRollupGap = `SELECT
    R.ROLLUP_TABLE NAME,
    SUM(S.TABLE_END_RID - R.END_RID) GAP,
    MAX(R.LAST_ELAPSED_MSEC) MSEC,
	MAX(R.LAST_WAKEUP_TIME) WAKEUP_TIME
FROM
    M$SYS_TABLES T,
    V$ROLLUP R,
    V$STORAGE_TAG_TABLES S
WHERE
    S.TABLE_END_RID <> 0
AND S.ID = T.ID
AND R.SOURCE_TABLE = T.NAME
GROUP BY NAME
ORDER BY NAME`

	var totalGap, count int64
	var lastWakeupTime time.Time
	var maxMsec float64
	var msec float64
	var name string
	var rollups int
	rows, err := conn.QueryContext(ctx, sqlRollupGap)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(&name, &count, &msec, &lastWakeupTime); err != nil {
			statzLog.Error("failed to scan rollup gap: %v", err)
			continue
		}
		name = strings.ToLower(name)

		g.Add("sys:rollup:"+name+":gap", float64(count), metric.GaugeType(metric.UnitShort))
		g.Add("sys:rollup:"+name+":last_elapse", float64(msec*float64(time.Millisecond)), metric.GaugeType(metric.UnitDuration))
		totalGap += count
		rollups++
		// find the maximum elapsed time among rollup tables after the last gather timestamp
		// Determine the time range for considering the last wakeup time relative to the gather timestamp.
		ts := g.Timestamp().Add(-1 * g.SamplingInterval())
		if lastWakeupTime.Compare(ts) >= 0 && msec > maxMsec {
			maxMsec = msec
		}
	}
	// only when there are rollup tables, add global rollup metrics
	if rollups > 0 {
		g.Add("sys:rollup_global:gap", float64(totalGap), metric.GaugeType(metric.UnitShort))
		g.Add("sys:rollup_global:last_elapse", float64(maxMsec*float64(time.Millisecond)), metric.GaugeType(metric.UnitDuration))
	}
	return nil
}

func queryRowInt64(ctx context.Context, conn *sql.Conn, sqlText string, params ...any) (int64, error) {
	var result int64
	row := conn.QueryRowContext(ctx, sqlText, params...)
	if err := row.Err(); err != nil {
		statzLog.Error("failed to query machbase: %v", err)
		return 0, err
	}
	if err := row.Scan(&result); err != nil {
		statzLog.Error("failed to scan machbase: %v", err)
		return 0, err
	}
	return result, nil
}

func collectMqttStatz(s *Server) func(g *metric.Gather) error {
	return func(g *metric.Gather) error {
		if s.mqttd == nil || s.mqttd.broker == nil {
			return errors.New("MQTT broker is not initialized")
		}
		nfo := s.mqttd.broker.Info
		g.Add("mqtt:recv_bytes", float64(nfo.BytesReceived), metric.GaugeType(metric.UnitBytes))
		g.Add("mqtt:send_bytes", float64(nfo.BytesSent), metric.GaugeType(metric.UnitBytes))
		g.Add("mqtt:recv_msgs", float64(nfo.MessagesReceived), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:send_msgs", float64(nfo.MessagesSent), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:drop_msgs", float64(nfo.MessagesDropped), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:send_pkts", float64(nfo.PacketsSent), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:recv_pkts", float64(nfo.PacketsReceived), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:retained", float64(nfo.Retained), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:subscriptions", float64(nfo.Subscriptions), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:clients", float64(nfo.ClientsTotal), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:clients_connected", float64(nfo.ClientsConnected), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:clients_disconnected", float64(nfo.ClientsDisconnected), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:inflight", float64(nfo.Inflight), metric.GaugeType(metric.UnitShort))
		g.Add("mqtt:inflight_dropped", float64(nfo.InflightDropped), metric.GaugeType(metric.UnitShort))
		return nil
	}
}

// collectPgWireStatz reports the PostgreSQL wire listener counters; nothing
// is reported while the listener is disabled.
func collectPgWireStatz(s *Server) func(g *metric.Gather) error {
	return func(g *metric.Gather) error {
		srv := s.pgwired.Load()
		if srv == nil {
			return nil
		}
		st := srv.Stats()
		g.Add("pgwire:sessions_active", float64(st.ActiveSessions), metric.GaugeType(metric.UnitShort))
		g.Add("pgwire:sessions", float64(st.Sessions), metric.GaugeType(metric.UnitShort))
		g.Add("pgwire:auth_failures", float64(st.AuthFailures), metric.GaugeType(metric.UnitShort))
		g.Add("pgwire:rejected", float64(st.RejectedSessions), metric.GaugeType(metric.UnitShort))
		g.Add("pgwire:queries", float64(st.Queries), metric.GaugeType(metric.UnitShort))
		g.Add("pgwire:rows", float64(st.Rows), metric.GaugeType(metric.UnitShort))
		g.Add("pgwire:errors", float64(st.Errors), metric.GaugeType(metric.UnitShort))
		g.Add("pgwire:canceled", float64(st.Canceled), metric.GaugeType(metric.UnitShort))
		g.Add("pgwire:timeouts", float64(st.Timeouts), metric.GaugeType(metric.UnitShort))
		return nil
	}
}

func collectTqlCacheStatz(g *metric.Gather) error {
	stat := tql.StatCache()
	g.Add("tql:cache:evictions", float64(stat.Evictions), metric.GaugeType(metric.UnitShort))
	g.Add("tql:cache:insertions", float64(stat.Insertions), metric.GaugeType(metric.UnitShort))
	g.Add("tql:cache:hits", float64(stat.Hits), metric.GaugeType(metric.UnitShort))
	g.Add("tql:cache:misses", float64(stat.Misses), metric.GaugeType(metric.UnitShort))
	g.Add("tql:cache:items", float64(stat.Items), metric.GaugeType(metric.UnitShort))
	return nil
}

// getServerInfoMap provides information that is required by `show info`,
// it returns key-value pairs of server information.
func (s *Server) getServerInfoMap() map[string]any {
	nfo := map[string]any{}
	if sinfo, err := s.getServerInfo(); err != nil {
		nfo["error"] = err.Error()
	} else {
		if v := sinfo.Version; v != nil {
			nfo["build.version"] = mods.DisplayVersion()
			nfo["build.hash"] = v.GitSHA
			nfo["build.timestamp"] = v.BuildTimestamp
			nfo["build.engine"] = v.Engine
		}
		if r := sinfo.Runtime; r != nil {
			nfo["runtime.os"] = r.OS
			nfo["runtime.arch"] = r.Arch
			nfo["runtime.pid"] = r.Pid
			nfo["runtime.uptime"] = util.HumanizeDurationWithFormat(time.Duration(r.UptimeInSecond)*time.Second, util.HumanizeDurationFormatSimple)
			nfo["runtime.processes"] = r.Processes
			nfo["runtime.goroutines"] = r.Goroutines
			if r.Mem != nil {
				nfo["mem.mallocs"] = util.HumanizeNumber(r.Mem["mallocs"])
				nfo["mem.frees"] = util.HumanizeNumber(r.Mem["frees"])
				nfo["mem.lives"] = util.HumanizeNumber(r.Mem["lives"])
				nfo["mem.sys"] = util.HumanizeByteCount(r.Mem["sys"])
				nfo["mem.heap_sys"] = util.HumanizeByteCount(r.Mem["heap_sys"])
				nfo["mem.heap_alloc"] = util.HumanizeByteCount(r.Mem["heap_alloc"])
				nfo["mem.heap_in_use"] = util.HumanizeByteCount(r.Mem["heap_in_use"])
				nfo["mem.stack_sys"] = util.HumanizeByteCount(r.Mem["stack_sys"])
				nfo["mem.stack_in_use"] = util.HumanizeByteCount(r.Mem["stack_in_use"])
			}
		}
	}
	return nfo
}

type ServerInfoResponse struct {
	Success bool     `json:"success"`
	Reason  string   `json:"reason"`
	Elapse  string   `json:"elapse"`
	Version *Version `json:"version"`
	Runtime *Runtime `json:"runtime"`
}

type Version struct {
	Major          int32  `json:"major"`
	Minor          int32  `json:"minor"`
	Patch          int32  `json:"patch"`
	GitSHA         string `json:"gitSHA"`
	BuildTimestamp string `json:"buildTimestamp"`
	BuildCompiler  string `json:"buildCompiler"`
	Engine         string `json:"engine"`
	EngineVersion  string `json:"engineVersion"`
}

type Runtime struct {
	OS             string            `json:"OS,omitempty"`
	Arch           string            `json:"arch,omitempty"`
	Pid            int32             `json:"pid,omitempty"`
	UptimeInSecond int64             `json:"uptimeInSecond,omitempty"`
	Processes      int32             `json:"processes,omitempty"`
	Goroutines     int32             `json:"goroutines,omitempty"`
	Mem            map[string]uint64 `json:"mem,omitempty"`
}

var maxProcessors int32
var pid int32
var ver *mods.Version

// getServerInfo returns runtime and version information.
//
// params:
//
// return: server information payload
func (s *Server) getServerInfo() (*ServerInfoResponse, error) {
	if maxProcessors == 0 {
		maxProcessors = int32(runtime.GOMAXPROCS(-1))
	}
	if ver == nil {
		ver = mods.GetVersion()
	}
	if pid == 0 {
		pid = int32(os.Getpid())
	}

	rsp := &ServerInfoResponse{
		Version: &Version{
			Engine:         mach.LinkInfo(),
			EngineVersion:  mach_native.Version,
			Major:          int32(ver.Major),
			Minor:          int32(ver.Minor),
			Patch:          int32(ver.Patch),
			GitSHA:         ver.GitSHA,
			BuildTimestamp: mods.BuildTimestamp(),
			BuildCompiler:  mods.BuildCompiler(),
		},
		Runtime: &Runtime{
			OS:             runtime.GOOS,
			Arch:           runtime.GOARCH,
			Pid:            pid,
			UptimeInSecond: int64(time.Since(s.startupTime).Seconds()),
			Processes:      maxProcessors,
			Goroutines:     int32(runtime.NumGoroutine()),
		},
	}

	mem := runtime.MemStats{}
	runtime.ReadMemStats(&mem)
	rsp.Runtime.Mem = map[string]uint64{
		"sys":               mem.Sys,
		"alloc":             mem.Alloc,
		"total_alloc":       mem.TotalAlloc,
		"lookups":           mem.Lookups,
		"mallocs":           mem.Mallocs,
		"frees":             mem.Frees,
		"lives":             mem.Mallocs - mem.Frees,
		"heap_alloc":        mem.HeapAlloc,
		"heap_sys":          mem.HeapSys,
		"heap_idle":         mem.HeapIdle,
		"heap_in_use":       mem.HeapInuse,
		"heap_released":     mem.HeapReleased,
		"heap_objects":      mem.HeapObjects,
		"stack_in_use":      mem.StackInuse,
		"stack_sys":         mem.StackSys,
		"mspan_in_use":      mem.MSpanInuse,
		"mspan_sys":         mem.MSpanSys,
		"mcache_in_use":     mem.MCacheInuse,
		"mcache_sys":        mem.MCacheSys,
		"buck_hash_sys":     mem.BuckHashSys,
		"gc_sys":            mem.GCSys,
		"other_sys":         mem.OtherSys,
		"gc_next":           mem.NextGC,
		"gc_last":           mem.LastGC,
		"gc_pause_total_ns": mem.PauseTotalNs,
	}
	return rsp, nil
}

type ServerStatzResponse struct {
	Statz []ServerStatz `json:"statz"`
}

type ServerStatz struct {
	Name string    `json:"name"`
	Spec *viz.Spec `json:"spec"`
}

// statzViz builds visualization specifications for metric names.
//
// params:
//   - names: metric names
//
// return: visualization specifications grouped by name
func statzViz(names []string) (*ServerStatzResponse, error) {
	v := spi.Visualizer()
	ret := &ServerStatzResponse{}
	for i, name := range names {
		var metricNames []string
		var fieldNames []string
		if strings.Contains(name, "#") {
			// support metric with tag, e.g. "cpu_usage#host=server1"
			parts := strings.SplitN(name, "#", 2)
			if len(parts) != 2 {
				continue
			}
			metricNames = append(metricNames, parts[0])
			fieldNames = append(fieldNames, parts[1])
		} else {
			metricNames = append(metricNames, name)
		}
		c := metric.Chart{ID: fmt.Sprintf("chart_%d", i), MetricNames: metricNames, FieldNames: fieldNames}
		v.AddChart(c)
	}
	for i := range names {
		spec, err := v.Generate(fmt.Sprintf("chart_%d", i), 0)
		if err != nil {
			return nil, err
		}
		ret.Statz = append(ret.Statz, ServerStatz{Name: names[i], Spec: spec})
	}
	return ret, nil
}

// statzKeys lists available metric keys with optional patterns.
//
// params:
//   - pattern: wildcard filters for metric keys
//
// return: sorted metric key names
func statzKeys(pattern []string) []string {
	prefix := spi.MetricsPrefix()
	if len(prefix) > 0 {
		prefix = prefix + ":"
	}
	if len(pattern) == 0 {
		pattern = []string{prefix + "*"}
	} else {
		for i, p := range pattern {
			pattern[i] = prefix + p
		}
	}
	filter := spi.QueryStatzFilter(pattern...)
	keys := make([]string, 0)
	expvar.Do(func(kv expvar.KeyValue) {
		if ok, _ := filter(kv.Key); !ok {
			return
		}
		if !strings.HasPrefix(kv.Key, prefix) {
			return
		}
		keys = append(keys, strings.TrimPrefix(kv.Key, prefix))
	})
	slices.Sort(keys)
	return keys
}

type StatzQueryResult struct {
	Columns []string `json:"columns"`
	Types   []string `json:"types"`
	Rows    [][]any  `json:"rows"`
}

// statzQuery queries metric time-series rows.
//
// params:
//   - maxRows: maximum row count
//   - pattern: wildcard filters for metric keys
//
// return: tabular metric query result
func statzQuery(maxRows int, pattern []string) (*StatzQueryResult, error) {
	prefix := spi.MetricsPrefix()
	if len(prefix) > 0 {
		prefix = prefix + ":"
	}
	for i, p := range pattern {
		pattern[i] = prefix + strings.ToLower(p)
	}

	statz := spi.QueryStatzRows(1*time.Minute, maxRows, spi.QueryStatzFilter(pattern...))
	if statz.Err != nil {
		return nil, statz.Err
	}

	ret := &StatzQueryResult{
		Columns: make([]string, len(statz.Cols)+1),
		Types:   make([]string, len(statz.Cols)+1),
		Rows:    make([][]any, len(statz.Rows)),
	}
	ret.Columns[0] = "time"
	ret.Types[0] = "datetime"
	for i, c := range statz.Cols {
		ret.Columns[i+1] = strings.TrimPrefix(c.Name, prefix)
		if statz.ValueTypes[i] == "i" {
			ret.Types[i+1] = "int64"
		} else {
			ret.Types[i+1] = c.Type.String()
		}
	}
	for i, r := range statz.Rows {
		ret.Rows[i] = make([]any, 0, len(r.Values)+1)
		ret.Rows[i] = append(ret.Rows[i], r.Timestamp.Format(time.RFC3339))
		ret.Rows[i] = append(ret.Rows[i], r.Values...)
	}
	return ret, nil
}
