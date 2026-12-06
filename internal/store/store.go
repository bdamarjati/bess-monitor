// Package store handles SQLite access.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	_ "modernc.org/sqlite"

	"bess-monitor/internal/ingest"
)

const baseSchema = `
CREATE TABLE IF NOT EXISTS readings (
	id            INTEGER PRIMARY KEY,
	device_id     TEXT NOT NULL,
	ts            INTEGER NOT NULL,
	status        REAL,
	error_code    INTEGER,
	bat_soc       REAL,
	bat_soh       REAL,
	bat_voltage   REAL,
	bat_current   REAL,
	bat_temp      REAL,
	bat_temps     TEXT,
	bat_cells     TEXT,
	cell_min_mv   INTEGER,
	cell_max_mv   INTEGER,
	solar_voltage REAL,
	solar_current REAL,
	solar_power   REAL,
	grid_voltage  REAL,
	grid_current  REAL,
	grid_power    REAL,
	grid_freq     REAL,
	load_voltage  REAL,
	load_current  REAL,
	load_power    REAL,
	load_freq     REAL
);
CREATE INDEX IF NOT EXISTS readings_device_ts ON readings(device_id, ts);

`

// rollupTable is the schema shared by readings_1m and readings_1h.
// ts is the start of the bucket; the primary key is the unique (device_id, ts) index.
const rollupTable = `
CREATE TABLE IF NOT EXISTS %s (
	device_id     TEXT NOT NULL,
	ts            INTEGER NOT NULL,
	status        REAL,
	error_code    INTEGER,
	bat_soc       REAL,
	bat_soh       REAL,
	bat_voltage   REAL,
	bat_current   REAL,
	bat_temp      REAL,
	cell_min_mv   INTEGER,
	cell_max_mv   INTEGER,
	solar_voltage REAL,
	solar_current REAL,
	solar_power   REAL,
	grid_voltage  REAL,
	grid_current  REAL,
	grid_power    REAL,
	grid_freq     REAL,
	load_voltage  REAL,
	load_current  REAL,
	load_power    REAL,
	load_freq     REAL,
	PRIMARY KEY (device_id, ts)
);`

const eventSchema = `CREATE TABLE IF NOT EXISTS device_events (
	id INTEGER PRIMARY KEY,
	device_id TEXT NOT NULL,
	ts INTEGER NOT NULL,
	status REAL,
	error_code INTEGER
);
CREATE INDEX IF NOT EXISTS device_events_device_ts ON device_events(device_id, ts DESC);`

var schema = baseSchema + fmt.Sprintf(rollupTable, "readings_1m") + fmt.Sprintf(rollupTable, "readings_1h") + eventSchema

const insertSQL = `INSERT INTO readings (
	device_id, ts, status, error_code,
	bat_soc, bat_soh, bat_voltage, bat_current, bat_temp, bat_temps, bat_cells, cell_min_mv, cell_max_mv,
	solar_voltage, solar_current, solar_power,
	grid_voltage, grid_current, grid_power, grid_freq,
	load_voltage, load_current, load_power, load_freq
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

type Store struct {
	db *sql.DB
}

// Open opens (or creates) the database at path and applies the schema.
func Open(path string) (*Store, error) {
	// Pragmas in the DSN apply to every pooled connection.
	dsn := "file:" + path +
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := ensureColumn(db, "readings", "bat_temp", "REAL"); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureColumn(db, "readings_1m", "bat_temp", "REAL"); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureColumn(db, "readings_1h", "bat_temp", "REAL"); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func ensureColumn(db *sql.DB, table, column, typ string) error {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return fmt.Errorf("inspect %s schema: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, dataType string
		var def any
		if err := rows.Scan(&cid, &name, &dataType, &notnull, &def, &pk); err != nil {
			return fmt.Errorf("inspect %s schema: %w", table, err)
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := db.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + typ); err != nil {
		return fmt.Errorf("migrate %s.%s: %w", table, column, err)
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// Insert writes all readings in one transaction.
func (s *Store) Insert(ctx context.Context, rs []ingest.Reading) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() // no-op after commit

	stmt, err := tx.PrepareContext(ctx, insertSQL)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	defer stmt.Close()

	for _, r := range rs {
		var prevStatus sql.NullFloat64
		var prevError sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT status, error_code FROM readings WHERE device_id=? ORDER BY ts DESC, id DESC LIMIT 1`, r.DeviceID).Scan(&prevStatus, &prevError)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("read prior state %s: %w", r.DeviceID, err)
		}
		if _, err := stmt.ExecContext(ctx, args(r)...); err != nil {
			return fmt.Errorf("insert %s: %w", r.DeviceID, err)
		}
		statusChanged := err == sql.ErrNoRows || !prevStatus.Valid || prevStatus.Float64 != r.Status
		var errCode int64
		if r.Battery.ErrorCode != nil {
			errCode = int64(*r.Battery.ErrorCode)
		}
		errorChanged := err == sql.ErrNoRows || prevError.Valid != (r.Battery.ErrorCode != nil) || (prevError.Valid && prevError.Int64 != errCode)
		if statusChanged || errorChanged {
			if _, err := tx.ExecContext(ctx, `INSERT INTO device_events(device_id,ts,status,error_code) VALUES(?,?,?,?)`, r.DeviceID, r.TS, r.Status, r.Battery.ErrorCode); err != nil {
				return fmt.Errorf("record event %s: %w", r.DeviceID, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// args maps a reading to insert parameters. Nil pointers become NULL.
func args(r ingest.Reading) []any {
	b := r.Battery
	var cellMin, cellMax any
	if lo, hi, ok := b.CellMinMax(); ok {
		cellMin, cellMax = lo, hi
	}
	return []any{
		r.DeviceID, r.TS, r.Status, b.ErrorCode,
		b.SoC, b.SoH, b.Voltage, b.Current, average(b.Temperature), jsonArray(b.Temperature), jsonArray(b.CellVoltage), cellMin, cellMax,
		r.Solar.Voltage, r.Solar.Current, r.Solar.Power,
		r.Grid.Voltage, r.Grid.Current, r.Grid.Power, r.Grid.Freq,
		r.Load.Voltage, r.Load.Current, r.Load.Power, r.Load.Freq,
	}
}

func average(v []float64) any {
	if len(v) == 0 {
		return nil
	}
	total := 0.0
	for _, n := range v {
		total += n
	}
	return total / float64(len(v))
}

// jsonArray encodes a slice as JSON text, or NULL when absent.
func jsonArray(v []float64) any {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v) // []float64 of finite values cannot fail
	return string(b)
}
