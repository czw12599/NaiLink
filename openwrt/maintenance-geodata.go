// SPDX-License-Identifier: AGPL-3.0-only
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/daeuniverse/dae/pkg/geodata"
	"google.golang.org/protobuf/proto"
)

// Validate a complete protobuf list one entry at a time, bounding peak memory.
// Each entry must have real domains/networks; HTML and empty protobufs fail.
func validateGeodata(name, kind string) error {
	file, err := os.Open(name)
	if err != nil {
		return errors.New("invalid_geodata")
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	entries := 0
	codes := map[string]bool{}
	for {
		tag, err := binary.ReadUvarint(reader)
		if err == io.EOF {
			break
		}
		if err != nil || tag != 10 {
			return errors.New("invalid_geodata")
		}
		size, err := binary.ReadUvarint(reader)
		if err != nil || size == 0 || size > 32<<20 {
			return errors.New("invalid_geodata")
		}
		data := make([]byte, int(size))
		if _, err = io.ReadFull(reader, data); err != nil {
			return errors.New("invalid_geodata")
		}
		code := ""
		if kind == "geoip.dat" {
			var entry geodata.GeoIP
			if proto.Unmarshal(data, &entry) != nil || len(entry.Cidr) == 0 {
				return errors.New("invalid_geodata")
			}
			code = entry.CountryCode
			for _, cidr := range entry.Cidr {
				if cidr == nil || len(cidr.Ip) != 4 && len(cidr.Ip) != 16 || cidr.Prefix > uint32(len(cidr.Ip)*8) {
					return errors.New("invalid_geodata")
				}
			}
		} else {
			var entry geodata.GeoSite
			if proto.Unmarshal(data, &entry) != nil || len(entry.Domain) == 0 {
				return errors.New("invalid_geodata")
			}
			code = entry.CountryCode
			for _, domain := range entry.Domain {
				if domain == nil || domain.Value == "" || domain.Type < 0 || domain.Type > geodata.Domain_Full {
					return errors.New("invalid_geodata")
				}
				if domain.Type == geodata.Domain_Regex {
					if _, err = regexp.Compile(domain.Value); err != nil {
						return errors.New("invalid_geodata")
					}
				}
			}
		}
		code = strings.ToLower(code)
		if code == "" || len(code) > 256 || codes[code] {
			return errors.New("invalid_geodata")
		}
		codes[code] = true
		entries++
		if entries > 20000 {
			return errors.New("invalid_geodata")
		}
	}
	if entries == 0 {
		return errors.New("invalid_geodata")
	}
	return nil
}

func switchGeodata(directory, target string) error {
	if target != "" && (filepath.Base(target) != target || !dataTag.MatchString(target)) {
		return errors.New("unsafe_state")
	}
	temporary, err := os.CreateTemp(directory, ".pointer-*")
	if err != nil {
		return err
	}
	name := temporary.Name()
	temporary.Close()
	os.Remove(name)
	defer os.Remove(name)
	if target == "" {
		return os.Remove(filepath.Join(directory, "current"))
	}
	if err = os.Symlink(target, name); err != nil {
		return err
	}
	return os.Rename(name, filepath.Join(directory, "current"))
}

// Only public release metadata is fetched. This path never creates a maintenance
// job, accesses the proxy API, downloads rule data or changes the active pointer.
func (m *maintenanceManager) checkGeodataLatest(parent context.Context) maintenanceStatus {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	respond := func(check *geodataReleaseCheck) maintenanceStatus {
		result := m.status()
		result.GeodataCheck = check
		return result
	}
	failure := func(code string) maintenanceStatus {
		return respond(&geodataReleaseCheck{Checked: m.now().Unix(), Code: code})
	}
	if privateDirectory(m.stateDir) != nil {
		return failure("unsafe_state")
	}
	var lock *os.File
	for {
		var err error
		lock, err = maintenanceLock(m.lockFile+".geodata-check", false)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return failure("unsafe_state")
		}
		select {
		case <-ctx.Done():
			return failure("download_timeout")
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer lock.Close()
	cache := filepath.Join(m.stateDir, "geodata-latest.json")
	var check geodataReleaseCheck
	if readMaintenanceJSON(cache, &check) == nil {
		age, cooldown := m.now().Unix()-check.Checked, int64(30)
		if check.Code != "" {
			cooldown = 3
		}
		if age >= 0 && age < cooldown && (check.Code != "" || dataTag.MatchString(check.Tag) && check.Version == check.Tag) {
			return respond(&check)
		}
	}
	check = geodataReleaseCheck{Checked: m.now().Unix()}
	tag, digests, err := m.geodataReleaseState(ctx)
	check.Checked = m.now().Unix()
	if err != nil {
		check.Code = maintenanceCode(err)
	} else {
		check.Version, check.Tag = tag, tag
		// The tag is pinned, so it cannot prove freshness on its own. When
		// the metadata carries asset digests, compare them with the active
		// pair so a mirror re-publish under the same tag is still detected.
		if digests != nil {
			if changed, known := m.geodataContentChanged(digests); known {
				check.Changed = &changed
			}
		}
	}
	if writeMaintenanceJSON(cache, check) != nil {
		check = geodataReleaseCheck{Checked: m.now().Unix(), Code: "state_failed"}
	}
	return respond(&check)
}

// Rule data is mirrored into this repository under a fixed release tag, so
// routers only ever talk to the project's own repository.
const geodataReleases = "https://github.com/czw12599/NaiLink/releases"
const geodataTag = "geodata-latest"
const geodataReleaseAPI = "https://api.github.com/repos/czw12599/NaiLink/releases/tags/" + geodataTag

func (m *maintenanceManager) geodataReleaseTag(ctx context.Context) (string, error) {
	tag, _, err := m.geodataReleaseState(ctx)
	return tag, err
}

// Resolves the pinned release and, when the API metadata carries them, the
// published asset digests. The website fallback confirms only the tag, so
// its digests are nil and content freshness stays unknown on that path.
func (m *maintenanceManager) geodataReleaseState(ctx context.Context) (string, map[string]string, error) {
	var release githubRelease
	err := m.getJSON(ctx, geodataReleaseAPI, &release)
	if err == nil {
		if release.Tag != geodataTag {
			return "", nil, errors.New("invalid_release")
		}
		if err = validateGeodataRelease(release); err != nil {
			return "", nil, err
		}
		return release.Tag, geodataReleaseDigests(release), nil
	}
	if !releaseWebsiteFallback(ctx, err) {
		return "", nil, err
	}
	tag, err := fixedGeodataWebsiteTag(ctx)
	return tag, nil, err
}

// Asset digests published in the release metadata (sha256:<hex>), keyed by
// asset name. Assets without a usable digest are absent; nil means the
// metadata carried no usable digest at all.
func geodataReleaseDigests(release githubRelease) map[string]string {
	var digests map[string]string
	for _, asset := range release.Assets {
		digest, ok := strings.CutPrefix(asset.Digest, "sha256:")
		if !ok || len(digest) != 64 {
			continue
		}
		if _, err := hex.DecodeString(digest); err != nil {
			continue
		}
		if digests == nil {
			digests = map[string]string{}
		}
		digests[asset.Name] = strings.ToLower(digest)
	}
	return digests
}

// Reports whether the active pair differs from the digests published in the
// release metadata. The second result is false when there is no managed
// active pair under the pinned tag or a digest is missing, leaving the
// outcome unknown rather than guessed.
func (m *maintenanceManager) geodataContentChanged(digests map[string]string) (bool, bool) {
	directory := filepath.Join(m.configDir, "geodata")
	var currentVersion releaseInfo
	if readMaintenanceJSON(filepath.Join(directory, "current", "version.json"), &currentVersion) != nil || currentVersion.Tag != geodataTag {
		return false, false
	}
	for _, name := range []string{"geoip.dat", "geosite.dat"} {
		digest, ok := digests[name]
		if !ok {
			return false, false
		}
		if verifyChecksum(filepath.Join(directory, "current", name), digest) != nil {
			return true, true
		}
	}
	return false, true
}

// The API and the website do not share reachability on every router network.
// The tag is pinned, so the fallback only confirms that the mirrored release
// page exists instead of discovering a moving "latest" tag.
func fixedGeodataWebsiteTag(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	client := maintenanceHTTPClient(false)
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, geodataReleases+"/tag/"+geodataTag, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", "NaiLink-maintenance")
	response, err := client.Do(request)
	if err != nil {
		return "", errors.New(downloadFailureCode(err))
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		return geodataTag, nil
	case http.StatusForbidden, http.StatusTooManyRequests:
		return "", errors.New("download_rate_limited")
	case http.StatusNotFound:
		return "", errors.New("invalid_release")
	default:
		return "", errors.New("download_http")
	}
}

func validateGeodataRelease(release githubRelease) error {
	if release.Draft || !dataTag.MatchString(release.Tag) {
		return errors.New("invalid_release")
	}
	assets := map[string]bool{}
	for _, asset := range release.Assets {
		assets[asset.Name] = true
	}
	for _, name := range []string{"geoip.dat", "geosite.dat", "geoip.dat.sha256sum", "geosite.dat.sha256sum"} {
		if !assets[name] {
			return errors.New("invalid_release")
		}
	}
	return nil
}

// Fetches the published checksum files — the same ones the download path
// verifies against — and reports whether the active pair matches them all.
func (m *maintenanceManager) geodataRemoteMatches(ctx context.Context, directory string) (bool, error) {
	base := geodataReleases + "/download/" + geodataTag + "/"
	for _, name := range []string{"geoip.dat", "geosite.dat"} {
		sums, err := m.releaseData(ctx, base+name+".sha256sum", 4096)
		if err != nil {
			return false, err
		}
		digest, err := checksumFor(sums, name)
		if err != nil {
			return false, err
		}
		if verifyChecksum(filepath.Join(directory, "current", name), digest) != nil {
			return false, nil
		}
	}
	return true, nil
}

func (m *maintenanceManager) updateGeodata(ctx context.Context, job *maintenanceJob) error {
	lock, err := maintenanceLock(m.installLock, false)
	if err != nil {
		return errors.New("busy")
	}
	defer lock.Close()
	// The top-priority config directory belongs to the user. Never overwrite it
	// or silently report success when custom data would shadow managed data.
	for _, name := range []string{"geoip.dat", "geosite.dat"} {
		if _, err = os.Lstat(filepath.Join(m.configDir, name)); err == nil || !os.IsNotExist(err) {
			return errors.New("custom_geodata")
		}
	}
	var state map[string]any
	if err = m.graph(ctx, `query{healthCheck}`, &state); err != nil {
		return err
	}
	directory := filepath.Join(m.configDir, "geodata")
	if err = privateDirectory(directory); err != nil {
		return errors.New("unsafe_state")
	}
	previous := ""
	if info, e := os.Lstat(filepath.Join(directory, "current")); e == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return errors.New("unsafe_state")
		}
		previous, e = os.Readlink(filepath.Join(directory, "current"))
		if e != nil || filepath.Base(previous) != previous || !dataTag.MatchString(previous) {
			return errors.New("unsafe_state")
		}
	} else if !os.IsNotExist(e) {
		return errors.New("unsafe_state")
	}
	tag, err := m.geodataReleaseTag(ctx)
	if err != nil {
		return err
	}
	// The tag is pinned, so it cannot prove freshness on its own: the mirror
	// may have replaced the data under the same tag, while the checksum
	// files staged beside the active pair always match that pair by
	// construction. Only the published checksums can prove the active pair
	// is still current; any mismatch (or a missing active file) falls
	// through to the full download below.
	var currentVersion releaseInfo
	if readMaintenanceJSON(filepath.Join(directory, "current", "version.json"), &currentVersion) == nil && currentVersion.Tag == tag {
		latest, err := m.geodataRemoteMatches(ctx, directory)
		if err != nil {
			return err
		}
		if latest {
			job.Target = tag
			job.Code = "already_latest"
			return nil
		}
	}
	stage, err := os.MkdirTemp(directory, "data-*")
	if err != nil {
		return errors.New("no_space")
	}
	installed := false
	defer func() {
		if !installed {
			os.RemoveAll(stage)
		}
	}()
	base := geodataReleases + "/download/" + geodataTag + "/"
	if err = m.save(job, "downloading"); err != nil {
		return errors.New("state_failed")
	}
	for _, name := range []string{"geoip.dat", "geosite.dat"} {
		if err = m.fetch(ctx, base+name+".sha256sum", filepath.Join(stage, name+".sha256sum"), 4096); err != nil {
			return errors.New(downloadFailureCode(err))
		}
		if err = m.fetch(ctx, base+name, filepath.Join(stage, name), 64<<20); err != nil {
			return errors.New(downloadFailureCode(err))
		}
		sums, _ := os.ReadFile(filepath.Join(stage, name+".sha256sum"))
		digest, e := checksumFor(sums, name)
		if e != nil {
			return e
		}
		if e = verifyChecksum(filepath.Join(stage, name), digest); e != nil {
			return e
		}
		if e = validateGeodata(filepath.Join(stage, name), name); e != nil {
			return e
		}
	}
	if err = writeMaintenanceJSON(filepath.Join(stage, "version.json"), releaseInfo{tag, tag, m.now().Unix()}); err != nil {
		return errors.New("state_failed")
	}
	// The control-plane actor activates this pair while reusing its current
	// configuration. It restores the old pointer before a failed load falls
	// back; calling the ordinary run mutation here would apply pending edits.
	for _, name := range []string{"geoip.dat", "geosite.dat"} {
		if _, e := os.Lstat(filepath.Join(m.configDir, name)); e == nil || !os.IsNotExist(e) {
			return errors.New("custom_geodata")
		}
	}
	if err = m.graph(ctx, `query{healthCheck}`, &state); err != nil {
		return err
	}
	if err = m.save(job, "applying"); err != nil {
		return errors.New("state_failed")
	}
	target := filepath.Base(stage)
	job.Batch, job.Target = target, tag
	if err = m.save(job, "applying"); err != nil {
		return errors.New("state_failed")
	}
	var result map[string]any
	err = m.graph(ctx, `mutation{activateGeodata(target:`+strconv.Quote(target)+`,previous:`+strconv.Quote(previous)+`)}`, &result)
	if err != nil {
		current, _ := os.Readlink(filepath.Join(directory, "current"))
		if err.Error() == "apply_failed" && current == previous {
			return err
		}
		// A lost response is not proof of rollback. Keep both batches so a
		// control-plane operation already in progress can finish safely.
		installed = true
		return errors.New("apply_unconfirmed")
	}
	current, _ := os.Readlink(filepath.Join(directory, "current"))
	if current != target {
		installed = true
		return errors.New("apply_unconfirmed")
	}
	var receipt maintenanceGeodataReceipt
	if readMaintenanceJSON(filepath.Join(directory, "activation.json"), &receipt) != nil || receipt.Target != target || receipt.State != "applied" {
		installed = true
		return errors.New("apply_unconfirmed")
	}
	// Keep only the active pair and one previous pair. Cleanup never traverses
	// symlinks or non-managed paths, and firmware/shared geodata is untouched.
	installed = true
	job.Target = tag
	entries, _ := os.ReadDir(directory)
	for _, entry := range entries {
		if entry.IsDir() && regexp.MustCompile(`^data-[0-9]+$`).MatchString(entry.Name()) && entry.Name() != target && entry.Name() != previous {
			var managed releaseInfo
			if readMaintenanceJSON(filepath.Join(directory, entry.Name(), "version.json"), &managed) == nil && managed.Tag == managed.Version && dataTag.MatchString(managed.Tag) {
				os.RemoveAll(filepath.Join(directory, entry.Name()))
			}
		}
	}
	return nil
}

// ---- Geodata automatic updates ----
//
// Manual updates stay available in the dialog at all times. When the user
// enables automatic updates, a marker line in the system crontab wakes
// geodata_auto_run every six hours; a run only downloads when the configured
// interval has elapsed and the upstream batch is newer than the active one.
// The download itself reuses updateGeodata, so validation, activation and
// rollback behave exactly like a manual update.

type geodataAutoSettings struct {
	Enabled       bool   `json:"enabled"`
	IntervalHours int    `json:"interval_hours"`
	LastCheck     int64  `json:"last_check,omitempty"`
	LastUpdate    int64  `json:"last_update,omitempty"`
	LastCode      string `json:"last_code,omitempty"`
}

const geodataAutoCronMarker = "# nailink-geodata-auto"
const geodataAutoCronLine = "13 */6 * * * /usr/libexec/daed/luci-proxy --maintenance geodata_auto_run " + geodataAutoCronMarker

func (m *maintenanceManager) geodataAutoPath() string {
	return filepath.Join(m.configDir, "geodata", "auto-update.json")
}

func (m *maintenanceManager) loadGeodataAuto() geodataAutoSettings {
	settings := geodataAutoSettings{IntervalHours: 24}
	if err := readMaintenanceJSON(m.geodataAutoPath(), &settings); err != nil {
		return geodataAutoSettings{IntervalHours: 24}
	}
	if settings.IntervalHours != 24 && settings.IntervalHours != 168 {
		settings.IntervalHours = 24
	}
	return settings
}

func (m *maintenanceManager) saveGeodataAuto(settings geodataAutoSettings) error {
	return writeMaintenanceJSON(m.geodataAutoPath(), settings)
}

// Settings arrive through the environment because the rpcd entry point only
// forwards fixed positional arguments, the same channel first-install core
// archives already use.
func (m *maintenanceManager) setGeodataAuto() maintenanceStatus {
	settings := m.loadGeodataAuto()
	switch os.Getenv("NAILINK_GEODATA_AUTO_ENABLED") {
	case "1", "true":
		settings.Enabled = true
	case "0", "false":
		settings.Enabled = false
	default:
		return maintenanceStatus{Code: "invalid_geodata_auto"}
	}
	switch os.Getenv("NAILINK_GEODATA_AUTO_INTERVAL") {
	case "24":
		settings.IntervalHours = 24
	case "168":
		settings.IntervalHours = 168
	default:
		return maintenanceStatus{Code: "invalid_geodata_auto"}
	}
	if err := m.syncGeodataAutoCron(settings.Enabled); err != nil {
		return maintenanceStatus{Code: "cron_failed"}
	}
	if err := m.saveGeodataAuto(settings); err != nil {
		return maintenanceStatus{Code: "state_failed"}
	}
	return m.status()
}

func (m *maintenanceManager) syncGeodataAutoCron(enabled bool) error {
	path := m.crontabFile
	if path == "" {
		path = "/etc/crontabs/root"
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, geodataAutoCronMarker) {
			continue
		}
		lines = append(lines, line)
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if enabled {
		lines = append(lines, geodataAutoCronLine)
	}
	content := strings.Join(lines, "\n")
	if content != "" {
		content += "\n"
	}
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	mode := os.FileMode(0600)
	if info, e := os.Lstat(path); e == nil {
		mode = info.Mode().Perm()
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".crontab-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err = temporary.WriteString(content); err == nil {
		err = temporary.Chmod(mode)
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(temporary.Name(), path); err != nil {
		return err
	}
	// BusyBox crond rescans the crontab directory, but a restart makes the
	// change effective immediately on firmware where it does not.
	if _, err = os.Stat("/etc/init.d/cron"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _ = m.run(ctx, "/etc/init.d/cron", "restart")
		cancel()
	}
	return nil
}

func (m *maintenanceManager) runGeodataAuto(parent context.Context) maintenanceStatus {
	settings := m.loadGeodataAuto()
	if !settings.Enabled {
		return m.status()
	}
	if settings.LastCheck > 0 {
		if elapsed := m.now().Unix() - settings.LastCheck; elapsed >= 0 && elapsed < int64(settings.IntervalHours)*3600 {
			return m.status()
		}
	}
	lock, err := maintenanceLock(m.lockFile, false)
	if err != nil {
		// A manual maintenance task owns the lock; the next tick retries.
		return m.status()
	}
	defer lock.Close()
	var existing maintenanceJob
	if readMaintenanceJSON(filepath.Join(m.stateDir, "job.json"), &existing) == nil &&
		(existing.State == "running" || existing.State == "queued" && !queuedMaintenanceStale(existing.Updated, m.now().Unix())) {
		return m.status()
	}
	checked := m.checkGeodataLatest(parent)
	settings.LastCheck = m.now().Unix()
	latest := ""
	if checked.GeodataCheck != nil && checked.GeodataCheck.Code == "" {
		latest = checked.GeodataCheck.Tag
	}
	if latest == "" {
		settings.LastCode = "check_failed"
		_ = m.saveGeodataAuto(settings)
		return m.status()
	}
	// Tag equality cannot prove freshness under the pinned tag. Only a
	// digest-proven match may skip the update job; otherwise updateGeodata
	// compares the published checksums itself and decides already_latest.
	if checked.GeodataCheck != nil && checked.GeodataCheck.Changed != nil && !*checked.GeodataCheck.Changed {
		settings.LastCode = "already_latest"
		_ = m.saveGeodataAuto(settings)
		return m.status()
	}
	id := make([]byte, 12)
	if _, err = rand.Read(id); err != nil {
		settings.LastCode = "state_failed"
		_ = m.saveGeodataAuto(settings)
		return m.status()
	}
	job := maintenanceJob{ID: hex.EncodeToString(id), Action: "geodata", State: "running", Started: m.now().Unix()}
	_ = m.save(&job, "checking")
	ctx, cancel := context.WithTimeout(parent, 12*time.Minute)
	err = m.updateGeodata(ctx, &job)
	cancel()
	job.State = "success"
	if err != nil {
		job.State = "error"
		job.Code = maintenanceCode(err)
		settings.LastCode = job.Code
	} else if job.Code == "already_latest" {
		settings.LastCode = "already_latest"
	} else {
		settings.LastCode = "updated"
		settings.LastUpdate = m.now().Unix()
	}
	_ = m.save(&job, "finished")
	_ = m.saveGeodataAuto(settings)
	return m.status()
}
