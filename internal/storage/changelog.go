package storage

import (
	"database/sql"
	"fmt"

	"github.com/ziembor/mailpit/internal/shortuuid"
)

// The change log records which messages have been added, updated or deleted, so that a client can
// be told what has changed since it last asked. It is written by triggers, so it records every way
// in which the messages change, including by other processes which share the database. It does not
// exist until EnableChangeLog is called, and from then on it is always written.

// ChangeKind is what happened to a message
type ChangeKind int

// The kinds of change. These are stored in the database, so their values must not be changed.
const (
	MessageAdded ChangeKind = iota
	MessageUpdated
	MessageDeleted
)

// Change is an entry of the change log
type Change struct {
	Seq  uint64
	ID   string
	Kind ChangeKind
}

// the setting which identifies this log, so that its positions are not mistaken for those of another
const changeLogSetting = "ChangeLogID"

// changeLogSize is the number of changes which are kept
var changeLogSize = 10000

// EnableChangeLog creates the change log if it does not exist
func EnableChangeLog() error {
	log, mailbox := tenant("changes"), tenant("mailbox")

	insert := func(name, when string, kind ChangeKind, row string) string {
		return fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s AFTER %s ON %s BEGIN INSERT INTO %s (ID, Kind) VALUES (%s.ID, %d); END`,
			tenant(name), when, mailbox, log, row, kind)
	}

	for _, statement := range []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (Seq INTEGER PRIMARY KEY AUTOINCREMENT, ID TEXT NOT NULL, Kind INTEGER NOT NULL)`, log),
		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s AFTER INSERT ON %s BEGIN DELETE FROM %s WHERE Seq <= NEW.Seq - %d; END`,
			tenant("changes_prune"), log, log, changeLogSize),
		insert("changes_added", "INSERT", MessageAdded, "NEW"),
		insert("changes_updated", "UPDATE OF Read", MessageUpdated, "NEW"),
		insert("changes_deleted", "DELETE", MessageDeleted, "OLD"),
	} {
		if _, err := db.Exec(statement); err != nil {
			return fmt.Errorf("[db] change log: %w", err)
		}
	}

	if SettingGet(changeLogSetting) == "" {
		return SettingPut(changeLogSetting, shortuuid.New())
	}

	return nil
}

// ChangeLogPosition returns the identifier of the change log and the number of its latest entry
func ChangeLogPosition() (string, uint64, error) {
	// use float64 for rqlite compatibility
	var seq sql.NullFloat64
	if err := db.QueryRow(`SELECT MAX(Seq) FROM ` + tenant("changes")).Scan(&seq); err != nil { // #nosec
		return "", 0, err
	}

	return SettingGet(changeLogSetting), uint64(seq.Float64), nil
}

// ChangesSince returns the entries of the change log after the given one. It returns false if it
// cannot, as they have been removed or the entry is not of this log.
func ChangesSince(since uint64) ([]Change, bool, error) {
	rows, err := db.Query(`SELECT Seq, ID, Kind FROM `+tenant("changes")+` WHERE Seq > ? ORDER BY Seq`, int64(since)) // #nosec
	if err != nil {
		return nil, false, err
	}

	changes := []Change{}
	for rows.Next() {
		var seq, kind float64
		var id string
		if err := rows.Scan(&seq, &id, &kind); err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		changes = append(changes, Change{Seq: uint64(seq), ID: id, Kind: ChangeKind(kind)})
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, false, err
	}

	// this is checked afterwards, so that nothing which is removed meanwhile goes unnoticed
	var first, last sql.NullFloat64
	if err := db.QueryRow(`SELECT MIN(Seq), MAX(Seq) FROM `+tenant("changes")).Scan(&first, &last); err != nil { // #nosec
		return nil, false, err
	}

	if since > uint64(last.Float64) || (first.Valid && since+1 < uint64(first.Float64)) {
		return nil, false, nil
	}

	return changes, true, nil
}
