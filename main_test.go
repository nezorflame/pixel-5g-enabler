package main

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func makeDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cfg.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for q := range strings.SplitSeq(`
		CREATE TABLE carrier_info (carrier_id INTEGER NOT NULL, mccmnc TEXT NOT NULL);
		CREATE TABLE carrier_name (carrier_id INTEGER NOT NULL UNIQUE, name TEXT NOT NULL);
		CREATE TABLE carrier_parent (carrier_id INTEGER NOT NULL UNIQUE, parent_id INTEGER NOT NULL);
		CREATE TABLE confnames (carrier_id INTEGER NOT NULL UNIQUE, name TEXT NOT NULL);
		CREATE TABLE confmap (carrier_id TEXT NOT NULL UNIQUE, parent_id TEXT, confman TEXT NOT NULL);
		INSERT INTO carrier_info VALUES (1937, '28301'), (1187, '310410'), (10001, '310410'), (5, '99901');
		INSERT INTO carrier_name VALUES (1937, 'ArmenTel'), (1187, 'AT&T');
		INSERT INTO carrier_parent VALUES (10001, 1187);
		INSERT INTO confnames VALUES (0, 'wildcard'), (2124, 'it_iliad'), (1187, 'us_att');
		INSERT INTO confmap VALUES ('0', NULL, 'wild'), ('2124', NULL, 'iliadhash'), ('1187', NULL, 'atthash')`, ";") {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func confmap(t *testing.T, path, cid string) string {
	t.Helper()
	db, _ := sql.Open("sqlite", path)
	defer db.Close()
	var c string
	db.QueryRow("SELECT confman FROM confmap WHERE carrier_id=?", cid).Scan(&c)
	return c
}

func mustPatch(t *testing.T, db string, ids []int, profile string, force bool) change {
	t.Helper()
	c, err := patchDB(db, ids, profile, force)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func expectErr(t *testing.T, db string, ids []int, profile, text string) {
	t.Helper()
	if _, err := patchDB(db, ids, profile, false); err == nil || !strings.Contains(err.Error(), text) {
		t.Fatalf("want error containing %q, got %v", text, err)
	}
}

func TestPatchDB(t *testing.T) {
	db := makeDB(t)

	// unsupported carrier (falls to wildcard) gets mapped
	if c := mustPatch(t, db, []int{1937}, "it_iliad", false); c != (change{1937, "ArmenTel", "it_iliad", "iliadhash", ""}) {
		t.Fatal(c)
	}
	if confmap(t, db, "1937") != "iliadhash" {
		t.Fatal("1937 not mapped")
	}

	// specific id unknown to cfg.db -> falls back to the MNO id
	if c := mustPatch(t, db, []int{99999, 5}, "it_iliad", false); c.CarrierID != 5 {
		t.Fatal(c)
	}
	expectErr(t, db, []int{99999}, "it_iliad", "-wildcard")

	// carriers with their own (or a parent's) profile are protected unless -force
	expectErr(t, db, []int{1187}, "it_iliad", "own modem profile 'us_att'")
	expectErr(t, db, []int{10001}, "it_iliad", "own modem profile 'us_att'")
	if c := mustPatch(t, db, []int{1187}, "it_iliad", true); c.Previous != "us_att" || confmap(t, db, "1187") != "iliadhash" {
		t.Fatal(c)
	}

	// re-patching our own row needs -force too and replaces, not duplicates
	expectErr(t, db, []int{1937}, "wildcard", "own modem profile 'it_iliad'")
	mustPatch(t, db, []int{1937}, "wildcard", true)
	if confmap(t, db, "1937") != "wild" {
		t.Fatal("1937 not remapped")
	}

	// wildcard mode remaps carrier 0 without -force
	if c := mustPatch(t, db, []int{0}, "it_iliad", false); c.Name != "all unknown SIMs" || c.Previous != "wildcard" || confmap(t, db, "0") != "iliadhash" {
		t.Fatal(c)
	}

	expectErr(t, db, []int{5}, "nope", "Available: it_iliad, us_att, wildcard")
}

func TestParseCarriers(t *testing.T) {
	dump := `
      mCarrierId: 1937
      mSpecificCarrierId: 1937
      mMnoCarrierId: 1937
      mCarrierName: ArmenTel
      mSpecificCarrierName: ArmenTel
        mCarrierId: -1
        mSpecificCarrierId: -1
        mMnoCarrierId: -1
        mCarrierName: null
      mCarrierId: 1937
      mSpecificCarrierId: 1937
      mMnoCarrierId: 1937
      mCarrierName: ArmenTel
      mCarrierId: 1187
      mSpecificCarrierId: 2050
      mMnoCarrierId: 1187
      mCarrierName: Cricket
`
	want := []sim{{1937, 1937, "ArmenTel"}, {2050, 1187, "Cricket"}}
	if got := parseCarriers(dump); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	if got := want[1].ids(); !reflect.DeepEqual(got, []int{2050, 1187}) {
		t.Fatal(got)
	}
}

func TestParseProps(t *testing.T) {
	p := parseProps("# comment\nro.vendor.build.id=CP41\nro.vendor.build.fingerprint=a/b=c\n\n")
	if p["ro.vendor.build.id"] != "CP41" || p["ro.vendor.build.fingerprint"] != "a/b=c" || len(p) != 2 {
		t.Fatal(p)
	}
}

func TestParseIDs(t *testing.T) {
	if got, err := parseIDs(" 1937, 1234,,1937"); err != nil || !reflect.DeepEqual(got, []int{1937, 1234}) {
		t.Fatal(got, err)
	}
	if got, err := parseIDs(""); err != nil || got != nil {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"abc", "0", "-5", "1937;1234"} {
		if _, err := parseIDs(bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}
