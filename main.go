package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	moduleID    = "carrier_5g"
	author      = "nezorflame"
	cfgDB       = "/firmware/carrierconfig/cfg.db" // path inside vendor.img
	fingerprint = "ro.vendor.build.fingerprint"    // the module replaces a vendor file, so pin the vendor build
	fwPath      = "system/vendor/firmware/carrierconfig/cfg.db"
)

var (
	sparseMagic = []byte{0x3a, 0xff, 0x26, 0xed}
	erofsMagic  = []byte{0xe2, 0xe1, 0xf5, 0xe0} // at offset 1024
	stdin       = bufio.NewReader(os.Stdin)
	tmp         string // removed by die, on Ctrl-C and at exit; holds a multi-GB vendor.img
)

const usage = `Usage: pixel-5g-enabler [flags] factory-image.zip

  pixel-5g-enabler image.zip                    detect the carrier over adb (or ask)
  pixel-5g-enabler image.zip -carrier-id 1937
  pixel-5g-enabler image.zip -carrier-id 1937,1234   several carriers in one module (dual SIM)
  pixel-5g-enabler image.zip -wildcard          remap the fallback used by every unknown SIM

Needs debugfs (package e2fsprogs); simg2img only for sparse images.
With several phones attached, set ANDROID_SERIAL.

Flags:
`

func main() {
	carrierIDs := flag.String("carrier-id", "", "Android carrier ids, comma-separated (default: read from the phone over adb)")
	wildcard := flag.Bool("wildcard", false, "remap the wildcard fallback (every SIM without its own profile) instead of one carrier")
	force := flag.Bool("force", false, "replace a carrier's own modem profile")
	profile := flag.String("profile", "it_iliad", "confnames profile to map to (also wildcard_5g, wildcard_5gsa)")
	out := flag.String("out", "out", "output dir")
	skipFingerprint := flag.Bool("skip-fingerprint-check", false, "skip vendor build fingerprint check in module scripts (useful with Play Integrity spoofing)")
	var yes bool
	flag.BoolVar(&yes, "y", false, "no prompts: fail unless exactly one SIM is detected over adb")
	flag.BoolVar(&yes, "yes", false, "same as -y")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage); flag.PrintDefaults() }

	// Allow flags after the image path, like `pixel-5g-enabler image.zip -carrier-id 1937`.
	var image string
	for args := os.Args[1:]; ; {
		_ = flag.CommandLine.Parse(args) // ExitOnError: exits instead of returning an error
		if args = flag.Args(); len(args) == 0 {
			break
		}
		if image != "" {
			quit("unexpected argument %q", args[0])
		}
		image, args = args[0], args[1:]
	}

	if image == "" {
		flag.Usage()
		os.Exit(2)
	}
	ids, err := parseIDs(*carrierIDs)
	check(err)
	groups := askCarrier(ids, *wildcard, yes)
	if st, err := os.Stat(image); err != nil || st.IsDir() {
		quit("not a file: %s", image)
	}
	tmp, err = os.MkdirTemp("", "pixel-5g-enabler-")
	check(err)
	defer os.RemoveAll(tmp)
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	go func() { <-interrupt; quit("interrupted") }()

	props, db := extractVendor(image, tmp)
	device, buildID, fp := props["ro.product.vendor.name"], props["ro.vendor.build.id"], props[fingerprint]
	if device == "" || buildID == "" || fp == "" {
		quit("vendor build.prop lacks product name, build id or %s", fingerprint)
	}
	changes := make([]change, 0, len(groups))
	for _, g := range groups {
		c, err := patchDB(db, g, *profile, *force)
		check(err)
		changes = append(changes, c)
	}
	check(os.MkdirAll(*out, 0o755))
	outZip, _ := filepath.Abs(filepath.Join(*out, fmt.Sprintf("%s-%s-%s-%s-%s.zip", moduleID, device, buildID, joinIDs(changes), *profile)))
	check(buildZip(outZip, db, fp, buildID, *skipFingerprint, changes))

	name := filepath.Base(outZip)
	fmt.Printf("Device %s, build %s\n", device, buildID)
	for _, c := range changes {
		prev := " (was: none -> wildcard fallback)"
		if c.Previous != "" {
			prev = " (was " + c.Previous + ")"
		}
		fmt.Printf("Carrier %d %s -> %s [%s]%s\n", c.CarrierID, c.Name, c.Profile, c.Confman, prev)
	}
	fmt.Printf("Module: %s\n", outZip)
	fmt.Printf("Install: adb push '%s' /data/local/tmp/ && adb shell su -c 'ksud module install /data/local/tmp/%s' && adb reboot\n", outZip, name)
}

func quit(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	if tmp != "" {
		os.RemoveAll(tmp)
	}
	os.Exit(1)
}

func check(err error) {
	if err != nil {
		quit("%s", err.Error())
	}
}

func prompt(text string) string {
	fmt.Print(text)
	line, _ := stdin.ReadString('\n')
	return strings.TrimSpace(line)
}

// openInnerZip returns the build dir name and the inner image-*.zip of a factory image.
// The inner zip is normally stored, so it is read in place; a compressed one is extracted to workdir.
func openInnerZip(f *os.File, workdir string) (string, *zip.Reader, error) {
	st, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	outer, err := zip.NewReader(f, st.Size())
	if err != nil {
		return "", nil, err
	}
	re := regexp.MustCompile(`/image-[^/]+\.zip$`)
	for _, zf := range outer.File {
		if !re.MatchString(zf.Name) {
			continue
		}
		buildDir, _, _ := strings.Cut(zf.Name, "/")
		if zf.UncompressedSize64 > math.MaxInt64 {
			return "", nil, fmt.Errorf("%s: bad size", zf.Name)
		}
		size := int64(zf.UncompressedSize64)
		var inner io.ReaderAt
		if zf.Method == zip.Store {
			off, err := zf.DataOffset()
			if err != nil {
				return "", nil, err
			}
			inner = io.NewSectionReader(f, off, size)
		} else {
			path := filepath.Join(workdir, "image.zip")
			if err := extract(zf, path); err != nil {
				return "", nil, err
			}
			tf, err := os.Open(path)
			if err != nil {
				return "", nil, err
			}
			inner = tf // lives until the process exits
		}
		r, err := zip.NewReader(inner, size)
		return buildDir, r, err
	}
	return "", nil, fmt.Errorf("%s: no image-*.zip inside - is this a factory image?", filepath.Base(f.Name()))
}

func extract(zf *zip.File, path string) error {
	src, err := zf.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.Create(path)
	if err != nil {
		return err
	}
	// G110: archive/zip stops at the declared UncompressedSize64; images are legitimately multi-GB.
	_, err = io.Copy(dst, src) //nolint:gosec
	if err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

func findDebugfs() string {
	// Homebrew keeps e2fsprogs keg-only; Debian/Fedora put debugfs in sbin, often off a user's PATH.
	for _, p := range []string{"/opt/homebrew/opt/e2fsprogs/sbin/debugfs", "/usr/local/opt/e2fsprogs/sbin/debugfs", "/usr/sbin/debugfs", "/sbin/debugfs"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("debugfs"); err == nil {
		return p
	}
	quit("debugfs not found: install e2fsprogs (brew, pacman -S, apt install, dnf install)")
	return ""
}

// extractVendor pulls cfg.db and build.prop out of the factory image's vendor.img.
func extractVendor(image, workdir string) (map[string]string, string) {
	debugfs := findDebugfs()
	f, err := os.Open(image)
	check(err)
	defer f.Close()
	buildDir, inner, err := openInnerZip(f, workdir)
	check(err)
	fmt.Printf("Extracting vendor.img from %s ...\n", buildDir)
	vendor := filepath.Join(workdir, "vendor.img")
	var vf *zip.File
	for _, zf := range inner.File {
		if zf.Name == "vendor.img" {
			vf = zf
		}
	}
	if vf == nil {
		quit("no vendor.img in %s", buildDir)
	}
	check(extract(vf, vendor))

	head := readHead(vendor)
	if bytes.Equal(head[:4], sparseMagic) {
		raw := filepath.Join(workdir, "vendor.raw.img")
		if out, err := exec.Command("simg2img", vendor, raw).CombinedOutput(); err != nil {
			quit("simg2img: %v\n%s", err, out)
		}
		vendor = raw
		head = readHead(vendor)
	}
	if bytes.Equal(head[1024:1028], erofsMagic) {
		// ponytail: add fsck.erofs --extract when a device needs it
		quit("vendor.img is erofs, only ext4 is supported (debugfs).")
	}

	db := filepath.Join(workdir, "cfg.db")
	if out, err := exec.Command(debugfs, "-R", "dump -p "+cfgDB+" "+db, vendor).CombinedOutput(); err != nil {
		quit("debugfs: %v\n%s", err, out)
	}
	if st, err := os.Stat(db); err != nil || st.Size() == 0 {
		quit("%s not found in vendor.img", cfgDB)
	}
	buildProp, err := exec.Command(debugfs, "-R", "cat /build.prop", vendor).Output()
	check(err)
	return parseProps(string(buildProp)), db
}

// readHead returns the first 1028 bytes of an image: enough for the sparse and erofs magics.
func readHead(path string) []byte {
	f, err := os.Open(path)
	check(err)
	defer f.Close()
	head := make([]byte, 1028)
	_, err = io.ReadFull(f, head)
	check(err)
	return head
}

func parseProps(text string) map[string]string {
	props := map[string]string{}
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			props[k] = v
		}
	}
	return props
}

type sim struct {
	Specific, MNO int
	Name          string
}

var carrierRe = regexp.MustCompile(`mCarrierId: (-?\d+)\s+mSpecificCarrierId: (-?\d+)\s+mMnoCarrierId: (-?\d+)\s+mCarrierName: (.*)`)

// parseCarriers returns each active SIM in `dumpsys activity service com.android.phone`.
func parseCarriers(dump string) []sim {
	var found []sim
	for _, m := range carrierRe.FindAllStringSubmatch(dump, -1) {
		if m[1] == "-1" {
			continue
		}
		spec, _ := strconv.Atoi(m[2])
		mno, _ := strconv.Atoi(m[3])
		s := sim{spec, mno, strings.TrimSpace(m[4])}
		dup := false
		for _, f := range found {
			dup = dup || f == s
		}
		if !dup {
			found = append(found, s)
		}
	}
	return found
}

func adbCarriers() []sim {
	cmd := exec.Command("adb", "shell", "dumpsys activity service com.android.phone")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && strings.Contains(stderr.String(), "more than one") {
		fmt.Println("Several devices over adb; set ANDROID_SERIAL to pick one.")
	}
	return parseCarriers(string(out))
}

// ids returns the candidate ids of a SIM, most specific first.
func (s sim) ids() []int {
	if s.MNO == s.Specific {
		return []int{s.Specific}
	}
	return []int{s.Specific, s.MNO}
}

// parseIDs parses the comma-separated -carrier-id value, dropping duplicates.
func parseIDs(s string) ([]int, error) {
	var ids []int
	for f := range strings.SplitSeq(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("bad carrier id %q", f)
		}
		if !slices.Contains(ids, n) {
			ids = append(ids, n)
		}
	}
	return ids, nil
}

// askCarrier returns one group of candidate ids per carrier to patch.
func askCarrier(ids []int, wildcard, yes bool) [][]int {
	if wildcard {
		return [][]int{{0}}
	}
	if len(ids) > 0 {
		groups := make([][]int, len(ids))
		for i, id := range ids {
			groups[i] = []int{id}
		}
		return groups
	}
	sims := adbCarriers()
	for i, s := range sims {
		network := ""
		if s.MNO != s.Specific {
			network = fmt.Sprintf(", network %d", s.MNO)
		}
		fmt.Printf("  [%d] SIM: %s (carrier id %d%s)\n", i+1, s.Name, s.Specific, network)
	}
	if len(sims) == 1 {
		return [][]int{sims[0].ids()}
	}
	if yes {
		quit("No single SIM detected over adb; pass -carrier-id or -wildcard.")
	}
	if len(sims) > 0 {
		n, err := strconv.Atoi(cmp.Or(prompt(fmt.Sprintf("SIM [1-%d]: ", len(sims))), "1"))
		if err != nil || n < 1 || n > len(sims) {
			quit("no such SIM")
		}
		return [][]int{sims[n-1].ids()}
	}
	ids, err := parseIDs(prompt("No phone/SIM over adb. Android carrier id(s) (e.g. 1937 or 1937,1234): "))
	if err != nil || len(ids) == 0 {
		quit("Need numeric carrier ids.")
	}
	return askCarrier(ids, false, yes)
}

type change struct {
	CarrierID                        int
	Name, Profile, Confman, Previous string
}

func profileName(db *sql.DB, confman string) string {
	var name string
	if db.QueryRow("SELECT n.name FROM confmap m JOIN confnames n ON n.carrier_id = m.carrier_id "+
		"WHERE m.confman=?", confman).Scan(&name) != nil {
		return confman
	}
	return name
}

// patchDB maps the first candidate carrier id known to cfg.db (0 = wildcard) to profile.
func patchDB(path string, candidates []int, profile string, force bool) (change, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return change{}, err
	}
	defer db.Close()

	carrierID := -1
	for _, c := range candidates {
		var one int
		if c == 0 || db.QueryRow("SELECT 1 FROM carrier_info WHERE carrier_id=?", c).Scan(&one) == nil {
			carrierID = c
			break
		}
	}
	if carrierID < 0 {
		return change{}, fmt.Errorf("carrier id %v is not in this image's cfg.db; "+
			"-wildcard remaps the fallback used by every unknown SIM", candidates)
	}

	var confman string
	err = db.QueryRow("SELECT m.confman FROM confnames n JOIN confmap m ON m.carrier_id = n.carrier_id "+
		"WHERE n.name=?", profile).Scan(&confman)
	if errors.Is(err, sql.ErrNoRows) {
		rows, err := db.Query("SELECT name FROM confnames ORDER BY name")
		if err != nil {
			return change{}, err
		}
		defer rows.Close()
		var names []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return change{}, err
			}
			names = append(names, n)
		}
		if err := rows.Err(); err != nil {
			return change{}, err
		}
		return change{}, fmt.Errorf("profile '%s' not found. Available: %s", profile, strings.Join(names, ", "))
	} else if err != nil {
		return change{}, err
	}

	// Own mapping, or inherited from a parent carrier. Replacing it drops the carrier's
	// tuned VoLTE/IMS/band settings, so only do that on request.
	var old string
	err = db.QueryRow("SELECT confman FROM confmap WHERE carrier_id=? UNION ALL "+
		"SELECT m.confman FROM carrier_parent p JOIN confmap m ON m.carrier_id = p.parent_id "+
		"WHERE p.carrier_id=?", strconv.Itoa(carrierID), carrierID).Scan(&old)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return change{}, err
	}
	previous := ""
	if old != "" {
		previous = profileName(db, old) // before the row is replaced
		if carrierID != 0 && !force {
			return change{}, fmt.Errorf("carrier %d already has its own modem profile '%s'. Replacing it loses "+
				"carrier-specific settings; use -force to do it anyway", carrierID, previous)
		}
	}

	name := strconv.Itoa(carrierID)
	if carrierID == 0 {
		name = "all unknown SIMs"
	} else {
		_ = db.QueryRow("SELECT name FROM carrier_name WHERE carrier_id=?", carrierID).Scan(&name) // none: keep the id
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO confmap (carrier_id, parent_id, confman) VALUES (?, NULL, ?)",
		strconv.Itoa(carrierID), confman); err != nil {
		return change{}, err
	}
	var integrity string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return change{}, fmt.Errorf("patched cfg.db failed integrity_check: %s %w", integrity, err)
	}
	return change{carrierID, name, profile, confman, previous}, nil
}

// joinIDs names the patched carriers in file names and versions, like 1937+1234.
func joinIDs(cs []change) string {
	ids := make([]string, len(cs))
	for i, c := range cs {
		ids[i] = strconv.Itoa(c.CarrierID)
	}
	return strings.Join(ids, "+")
}

func buildZip(outZip, dbPath, fp, buildID string, skipFingerprint bool, cs []change) error {
	names, descs := make([]string, len(cs)), make([]string, len(cs))
	for i, c := range cs {
		names[i], descs[i] = c.Name, fmt.Sprintf("%d (%s)", c.CarrierID, c.Name)
	}
	profile := cs[0].Profile
	prop := fmt.Sprintf("id=%s\nname=Carrier 5G (%s -> %s)\nversion=%s-%s-%s\nversionCode=%d\nauthor=%s\n"+
		"description=Maps modem carrier %s to cfg.db profile %s. Built for %s only.\n",
		moduleID, strings.Join(names, ", "), profile, buildID, joinIDs(cs), profile, time.Now().Unix(), author,
		strings.Join(descs, ", "), profile, buildID)
	// Refuse to install on another device/build, and switch itself off after an OTA:
	// a cfg.db from a different firmware must never be overlaid.
	var customize, postFs string
	if skipFingerprint {
		customize = fmt.Sprintf("chcon u:object_r:vendor_fw_file:s0 \"$MODPATH/%s\"\n", fwPath)
		postFs = fmt.Sprintf("MODDIR=${0%%/*}\nchcon u:object_r:vendor_fw_file:s0 \"$MODDIR/%s\"\n", fwPath)
	} else {
		customize = fmt.Sprintf("[ \"$(getprop %[1]s)\" = \"%[2]s\" ] || "+
			"abort \"! Module built for %[2]s, device is $(getprop %[1]s). Rebuild it.\"\n"+
			"chcon u:object_r:vendor_fw_file:s0 \"$MODPATH/%[3]s\"\n", fingerprint, fp, fwPath)
		postFs = fmt.Sprintf("MODDIR=${0%%/*}\n"+
			"if [ \"$(getprop %[1]s)\" != \"%[2]s\" ]; then touch \"$MODDIR/disable\"; exit 0; fi\n"+
			"chcon u:object_r:vendor_fw_file:s0 \"$MODDIR/%[3]s\"\n", fingerprint, fp, fwPath)
	}
	cfg, err := os.ReadFile(dbPath)
	if err != nil {
		return err
	}

	f, err := os.Create(outZip)
	if err != nil {
		return err
	}
	z := zip.NewWriter(f)
	for _, e := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"module.prop", []byte(prop), 0o644},
		{"customize.sh", []byte(customize), 0o755},
		{"post-fs-data.sh", []byte(postFs), 0o755},
		{fwPath, cfg, 0o644},
	} {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: time.Now()}
		h.SetMode(e.mode)
		w, err := z.CreateHeader(h)
		if err != nil {
			f.Close()
			return err
		}
		if _, err := w.Write(e.data); err != nil {
			f.Close()
			return err
		}
	}
	if err := z.Close(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
