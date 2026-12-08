// EloHeaven Uploader: reads the logged-in account from the local Riot Client /
// League Client and uploads it to EloHeaven. Open it, it uploads, press OK.
package main

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const defaultServer = "https://eloheaven.pw"

/* ------------------------------ Windows UI ------------------------------ */

var (
	user32      = syscall.NewLazyDLL("user32.dll")
	pMessageBox = user32.NewProc("MessageBoxW")
)

const (
	mbOK        = 0x0
	mbIconInfo  = 0x40
	mbIconError = 0x10
	mbIconWarn  = 0x30
	mbTopMost   = 0x40000
)

func msgBox(title, text string, icon uintptr) {
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	pMessageBox.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), mbOK|icon|mbTopMost)
}

func hiddenCmd(name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return c
}

func powershell(script string) (string, error) {
	out, err := hiddenCmd("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script).Output()
	return strings.TrimSpace(string(out)), err
}

func inputBox(prompt, title string) string {
	esc := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
	c := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command",
		"Add-Type -AssemblyName Microsoft.VisualBasic; [Microsoft.VisualBasic.Interaction]::InputBox('"+esc(prompt)+"','"+esc(title)+"','')")
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} // no console, but the dialog stays visible
	b, err := c.Output()
	logf("inputBox: err=%v len=%d", err, len(strings.TrimSpace(string(b))))
	return strings.TrimSpace(string(b))
}

/* -------------------------------- logging ------------------------------- */

var logFile *os.File

func logf(format string, a ...any) {
	if logFile == nil {
		return
	}
	fmt.Fprintf(logFile, time.Now().Format("15:04:05 ")+format+"\n", a...)
}

func openLog() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	logFile, _ = os.Create(filepath.Join(filepath.Dir(exe), "uploader.log"))
}

/* -------------------------------- config -------------------------------- */

type Config struct {
	Server string `json:"server"`
	Key    string `json:"key"`
}

func configPath() string {
	dir := os.Getenv("APPDATA")
	if dir == "" {
		dir, _ = os.UserConfigDir()
	}
	return filepath.Join(dir, "EloHeaven", "uploader.json")
}

func loadConfig() Config {
	var c Config
	if b, err := os.ReadFile(configPath()); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.Key == "" { // optional: key.txt next to the exe
		if exe, err := os.Executable(); err == nil {
			if b, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "key.txt")); err == nil {
				c.Key = strings.TrimSpace(string(b))
			}
		}
	}
	if c.Server == "" {
		c.Server = defaultServer
	}
	c.Server = strings.TrimRight(c.Server, "/")
	return c
}

func saveConfig(c Config) {
	p := configPath()
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	b, _ := json.MarshalIndent(c, "", "  ")
	_ = os.WriteFile(p, b, 0o600)
}

/* ---------------------------- local Riot APIs ---------------------------- */

type local struct {
	base string
	auth string
	hc   *http.Client
}

func newLocal(port, password string) *local {
	return &local{
		base: "https://127.0.0.1:" + port,
		auth: "Basic " + base64.StdEncoding.EncodeToString([]byte("riot:"+password)),
		hc: &http.Client{
			Timeout: 10 * time.Second,
			// The Riot/League clients use a self-signed cert on localhost only.
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		},
	}
}

func (l *local) get(path string, out any) error { return l.do("GET", path, out) }

func (l *local) do(method, path string, out any) error {
	var body io.Reader
	if method == "POST" {
		body = strings.NewReader("{}")
	}
	req, _ := http.NewRequest(method, l.base+path, body)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", l.auth)
	req.Header.Set("Accept", "application/json")
	res, err := l.hc.Do(req)
	if err != nil {
		logf("%s %s -> %v", method, path, err)
		return err
	}
	defer res.Body.Close()
	logf("%s %s -> %d", method, path, res.StatusCode)
	if res.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", path, res.StatusCode)
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func parseLockfile(path string) (port, password string, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	p := strings.Split(strings.TrimSpace(string(b)), ":")
	if len(p) < 5 {
		return "", "", false
	}
	return p[2], p[3], true
}

func riotClient() *local {
	if port, pw, ok := parseLockfile(filepath.Join(os.Getenv("LOCALAPPDATA"), "Riot Games", "Riot Client", "Config", "lockfile")); ok {
		return newLocal(port, pw)
	}
	return nil
}

var (
	rePort  = regexp.MustCompile(`--app-port=(\d+)`)
	reToken = regexp.MustCompile(`--remoting-auth-token=([\w-]+)`)
	reDir   = regexp.MustCompile(`--install-directory=([^"]+?)(?:"|\s--|$)`)
)

func leagueClient() *local {
	// 1. Ask Windows for the running LeagueClientUx command line (works for any install folder).
	out, err := powershell(`(Get-CimInstance Win32_Process -Filter "name='LeagueClientUx.exe'" | Select-Object -First 1).CommandLine`)
	logf("LeagueClientUx lookup: err=%v found=%v", err, out != "")
	if err == nil && out != "" {
		if p, t := rePort.FindStringSubmatch(out), reToken.FindStringSubmatch(out); p != nil && t != nil {
			return newLocal(p[1], t[1])
		}
		if d := reDir.FindStringSubmatch(out); d != nil {
			if port, pw, ok := parseLockfile(filepath.Join(strings.TrimSpace(d[1]), "lockfile")); ok {
				return newLocal(port, pw)
			}
		}
	}
	// 2. Fall back to the lockfile in common install folders.
	dirs := []string{`C:\Riot Games\League of Legends`, `D:\Riot Games\League of Legends`, `E:\Riot Games\League of Legends`}
	if b, err := os.ReadFile(filepath.Join(os.Getenv("ProgramData"), "Riot Games", "Metadata", "league_of_legends.live", "league_of_legends.live.product_settings.yaml")); err == nil {
		if m := regexp.MustCompile(`product_install_full_path:\s*"?([^"\r\n]+)"?`).FindSubmatch(b); m != nil {
			dirs = append([]string{strings.TrimSpace(string(m[1]))}, dirs...)
		}
	}
	for _, d := range dirs {
		if port, pw, ok := parseLockfile(filepath.Join(d, "lockfile")); ok {
			return newLocal(port, pw)
		}
	}
	return nil
}

/* -------------------------------- payload -------------------------------- */

type Restriction struct {
	Code           string `json:"code"`
	Label          string `json:"label"`
	Severity       string `json:"severity"` // "ban" | "warn"
	Until          *int64 `json:"until,omitempty"`
	GamesRemaining *int   `json:"gamesRemaining,omitempty"`
}

type QueueInfo struct {
	Placements int    `json:"placements"` // games left, 0 = not in placements
	Tier       string `json:"tier,omitempty"`
	Division   string `json:"division,omitempty"`
	PrevTier   string `json:"prevTier,omitempty"`
	PrevDiv    string `json:"prevDivision,omitempty"`
}

type Payload struct {
	UserKey      string        `json:"userkey"`
	Puuid        string        `json:"puuid"`
	GameName     string        `json:"gameName,omitempty"`
	TagLine      string        `json:"tagLine,omitempty"`
	Level        *int          `json:"level,omitempty"`
	ProfileIcon  *int          `json:"profileIcon,omitempty"`
	BE           *int          `json:"be,omitempty"`
	RP           *int          `json:"rp,omitempty"`
	Champions    []int         `json:"champions,omitempty"`
	Banned       *bool         `json:"banned,omitempty"`
	BanUntil     *int64        `json:"banUntil,omitempty"`
	BanInfo      *string       `json:"banInfo,omitempty"`
	Restrictions []Restriction `json:"restrictions"`
	Solo         *QueueInfo    `json:"solo,omitempty"`
	Flex         *QueueInfo    `json:"flex,omitempty"`
}

func ip(v int) *int { return &v }

/* --------------------------- Riot Client: bans --------------------------- */

func readRiotClient(rc *local, p *Payload) error {
	var wrap struct {
		UserInfo string `json:"userInfo"`
	}
	if err := rc.get("/rso-auth/v1/authorization/userinfo", &wrap); err != nil {
		return err
	}
	var ui struct {
		Sub  string `json:"sub"`
		Acct struct {
			GameName string `json:"game_name"`
			TagLine  string `json:"tag_line"`
		} `json:"acct"`
		Ban struct {
			Restrictions []struct {
				Type   string `json:"type"`
				Reason string `json:"reason"`
				Scope  string `json:"scope"`
				Dat    struct {
					ExpirationMillis int64 `json:"expirationMillis"`
				} `json:"dat"`
			} `json:"restrictions"`
		} `json:"ban"`
	}
	if err := json.Unmarshal([]byte(wrap.UserInfo), &ui); err != nil || ui.Sub == "" {
		return errors.New("riot client not logged in")
	}
	if p.Puuid == "" {
		p.Puuid = ui.Sub
	}
	if p.GameName == "" {
		p.GameName, p.TagLine = ui.Acct.GameName, ui.Acct.TagLine
	}
	banned := false
	now := time.Now().UnixMilli()
	for _, r := range ui.Ban.Restrictions {
		logf("restriction: type=%s scope=%s reason=%s exp=%d", r.Type, r.Scope, r.Reason, r.Dat.ExpirationMillis)
	}
	for _, r := range ui.Ban.Restrictions {
		if r.Scope != "" && r.Scope != "lol" && r.Scope != "riot" {
			continue // e.g. a Valorant-only restriction
		}
		t := strings.ToUpper(r.Type)
		reason := strings.ReplaceAll(strings.ToLower(r.Reason), "_", " ")
		exp0 := r.Dat.ExpirationMillis
		isBan := strings.Contains(t, "BAN") && !strings.Contains(t, "CHAT") && !strings.Contains(t, "TEXT")
		switch {
		case strings.Contains(t, "PERMANENT") || (isBan && exp0 <= 0):
			banned = true
			info := "Permanent ban"
			if reason != "" {
				info += " (" + reason + ")"
			}
			p.BanInfo = &info
			p.Restrictions = append(p.Restrictions, Restriction{Code: r.Type, Label: info, Severity: "ban"})
		case isBan || strings.Contains(t, "TIMEBAN"):
			exp := r.Dat.ExpirationMillis
			if exp > 0 && exp < now {
				continue
			}
			label := "Temporary ban"
			if exp > 0 {
				p.BanUntil = &exp
				label += " until " + time.UnixMilli(exp).Format("2 Jan 2006 15:04")
			}
			if reason != "" {
				label += " (" + reason + ")"
			}
			p.Restrictions = append(p.Restrictions, Restriction{Code: r.Type, Label: label, Severity: "ban", Until: nonZero(exp)})
		}
	}
	p.Banned = &banned
	return nil
}

func nonZero(v int64) *int64 {
	if v <= 0 {
		return nil
	}
	return &v
}

func humanize(code string) string {
	code = strings.TrimSuffix(code, "Restriction")
	code = regexp.MustCompile(`([a-z])([A-Z])`).ReplaceAllString(code, "$1 $2")
	code = strings.ReplaceAll(code, "_", " ")
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return "Restriction"
	}
	return strings.ToUpper(code[:1]) + code[1:]
}

/* ------------------------- League Client: the rest ------------------------ */

func readLeague(lc *local, p *Payload) error {
	var s struct {
		Puuid         string `json:"puuid"`
		SummonerID    int64  `json:"summonerId"`
		GameName      string `json:"gameName"`
		TagLine       string `json:"tagLine"`
		SummonerLevel int    `json:"summonerLevel"`
		ProfileIconID int    `json:"profileIconId"`
	}
	if err := lc.get("/lol-summoner/v1/current-summoner", &s); err != nil || s.Puuid == "" {
		return errors.New("league client not logged in")
	}
	if p.Puuid != "" && p.Puuid != s.Puuid {
		return errors.New("the Riot Client and League Client are logged into different accounts")
	}
	p.Puuid = s.Puuid
	if s.GameName != "" {
		p.GameName, p.TagLine = s.GameName, s.TagLine
	}
	p.Level, p.ProfileIcon = ip(s.SummonerLevel), ip(s.ProfileIconID)

	// Wallet
	var w map[string]any
	q := url.QueryEscape(`["RP","lol_blue_essence"]`)
	if lc.get("/lol-inventory/v1/wallet?currencyTypes="+q, &w) == nil {
		if v, ok := num(w["lol_blue_essence"]); ok {
			p.BE = ip(v)
		}
		if v, ok := num(w["RP"]); ok {
			p.RP = ip(v)
		}
	}
	if p.BE == nil || p.RP == nil {
		var old struct {
			IP *int `json:"ip"`
			RP *int `json:"rp"`
		}
		if lc.get("/lol-store/v1/wallet", &old) == nil {
			if p.BE == nil {
				p.BE = old.IP
			}
			if p.RP == nil {
				p.RP = old.RP
			}
		}
	}

	// Owned champions (not free rotation, not rentals)
	var champs []struct {
		ID        int `json:"id"`
		Ownership struct {
			Owned  bool `json:"owned"`
			Rental struct {
				Rented bool `json:"rented"`
			} `json:"rental"`
		} `json:"ownership"`
	}
	owned := []int{}
	if lc.get(fmt.Sprintf("/lol-champions/v1/inventories/%d/champions-minimal", s.SummonerID), &champs) == nil {
		for _, c := range champs {
			if c.ID > 0 && c.Ownership.Owned && !c.Ownership.Rental.Rented {
				owned = append(owned, c.ID)
			}
		}
	} else {
		var inv []struct {
			ItemID        int    `json:"itemId"`
			OwnershipType string `json:"ownershipType"`
		}
		if lc.get("/lol-inventory/v2/inventory/CHAMPION", &inv) == nil {
			for _, c := range inv {
				if c.ItemID > 0 && c.OwnershipType == "OWNED" {
					owned = append(owned, c.ItemID)
				}
			}
		}
	}
	if len(owned) > 0 {
		sort.Ints(owned)
		p.Champions = owned
	}

	// Ranked / placements
	var rs struct {
		QueueMap map[string]struct {
			Tier                      string `json:"tier"`
			Division                  string `json:"division"`
			IsProvisional             bool   `json:"isProvisional"`
			ProvisionalGamesRemaining int    `json:"provisionalGamesRemaining"`
			PreviousSeasonEndTier     string `json:"previousSeasonEndTier"`
			PreviousSeasonEndDivision string `json:"previousSeasonEndDivision"`
		} `json:"queueMap"`
	}
	if lc.get("/lol-ranked/v1/current-ranked-stats", &rs) == nil {
		pick := func(k string) *QueueInfo {
			e, ok := rs.QueueMap[k]
			if !ok {
				return nil
			}
			qi := &QueueInfo{}
			if e.IsProvisional && e.ProvisionalGamesRemaining > 0 {
				qi.Placements = e.ProvisionalGamesRemaining
			}
			if validTier(e.Tier) {
				qi.Tier, qi.Division = e.Tier, validDiv(e.Division)
			}
			if validTier(e.PreviousSeasonEndTier) {
				qi.PrevTier, qi.PrevDiv = e.PreviousSeasonEndTier, validDiv(e.PreviousSeasonEndDivision)
			}
			return qi
		}
		p.Solo, p.Flex = pick("RANKED_SOLO_5x5"), pick("RANKED_FLEX_SR")
	}

	// Queue eligibility for Solo/Duo (420) and Flex (440): ranked locks, normals required, low prio...
	var elig []struct {
		QueueID      int  `json:"queueId"`
		Eligible     bool `json:"eligible"`
		Restrictions []struct {
			Code    string         `json:"restrictionCode"`
			Args    map[string]any `json:"restrictionArgs"`
			Expires int64          `json:"expiredTimestamp"`
		} `json:"restrictions"`
	}
	eligOK := lc.get("/lol-lobby/v2/eligibility/game-select-eligibility-self", &elig) == nil ||
		lc.do("POST", "/lol-lobby/v2/eligibility/game-select-eligibility-self", &elig) == nil ||
		lc.do("POST", "/lol-lobby/v2/eligibility/self", &elig) == nil
	if eligOK {
		for _, e := range elig {
			if e.QueueID != 420 {
				continue
			}
			for _, r := range e.Restrictions {
				if r.Code == "PlayerTimedRestriction" || r.Code == "QueueDodgerRestriction" || r.Code == "PlayerDodgeRestriction" {
					continue // short queue timers don't lock ranked
				}
				addRestriction(p, eligibilityRestriction(r.Code, r.Args, r.Expires))
			}
		}
	}

	// Ranked restriction from player behavior (e.g. "play N normal games before ranked").
	var rr map[string]any
	if lc.get("/lol-player-behavior/v1/ranked-restriction", &rr) == nil {
		for k, v := range rr {
			if n, ok := num(v); ok && n > 0 && strings.Contains(strings.ToLower(k), "games") {
				addRestriction(p, Restriction{Code: "RankedRestriction", Label: fmt.Sprintf("Ranked locked: %d normal games left", n), Severity: "warn", GamesRemaining: ip(n)})
				break
			}
		}
	}
	return nil
}

func eligibilityRestriction(code string, args map[string]any, expires int64) Restriction {
	r := Restriction{Code: code, Severity: "warn", Until: nonZero(expires)}
	for k, v := range args {
		if n, ok := num(v); ok && n > 0 && strings.Contains(strings.ToLower(k), "game") {
			r.GamesRemaining = ip(n)
		}
	}
	games := func(base string) string {
		if r.GamesRemaining != nil {
			return fmt.Sprintf("%s: %d games left", base, *r.GamesRemaining)
		}
		return base
	}
	switch code {
	case "PrerequisiteQueuesNotPlayedRestriction":
		r.Label = games("Ranked locked: needs normal games first")
	case "RankedRestrictedRestriction", "RankedLockoutRestriction":
		r.Label = games("Ranked restricted")
	case "PlayerLevelRestriction", "PlayerMinLevelRestriction":
		r.Label = "Below level 30 (can't play ranked)"
	case "PlayerMinorRestriction", "PlayerMinimumChampionsOwnedRestriction":
		r.Label = "Not enough champions for ranked"
	case "LeaverBusterRestriction", "PlayerLeaverBusterRestriction", "PlayerLeaverTaintedWarningRestriction":
		r.Label = games("Low priority queue / leaver penalty")
	case "PlayerTimedRestriction", "QueueDodgerRestriction", "PlayerDodgeRestriction":
		r.Label = "Queue timer / dodge penalty"
	case "PlayerBannedRestriction", "PlayerRankedSuspendedRestriction":
		r.Label = "Suspended from ranked"
		r.Severity = "ban"
	default:
		r.Label = games(humanize(code))
	}
	if r.Until != nil {
		r.Label += " (until " + time.UnixMilli(*r.Until).Format("2 Jan 15:04") + ")"
	}
	return r
}

func addRestriction(p *Payload, r Restriction) {
	for _, x := range p.Restrictions {
		if x.Code == r.Code {
			return
		}
	}
	p.Restrictions = append(p.Restrictions, r)
}

func validTier(t string) bool {
	t = strings.ToUpper(t)
	return t != "" && t != "NONE" && t != "UNRANKED"
}
func validDiv(d string) string {
	if d == "NA" || d == "NONE" {
		return ""
	}
	return d
}

func num(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

/* --------------------------------- upload -------------------------------- */

func upload(cfg Config, p *Payload) (map[string]any, int, error) {
	b, _ := json.Marshal(p)
	req, _ := http.NewRequest("POST", cfg.Server+"/api/client/accountdata", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "EloHeaven-Uploader/1.0")
	res, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	var out map[string]any
	_ = json.Unmarshal(body, &out)
	return out, res.StatusCode, nil
}

func main() {
	const title = "EloHeaven Uploader"
	openLog()
	defer func() {
		if r := recover(); r != nil {
			logf("PANIC: %v", r)
			msgBox(title, fmt.Sprintf("Unexpected error: %v", r), mbIconError)
		}
	}()
	cfg := loadConfig()
	logf("config: server=%s key_set=%v", cfg.Server, cfg.Key != "")
	if cfg.Key == "" {
		cfg.Key = inputBox("Paste your EloHeaven client key (Settings → Desktop client on the website):", title)
		if cfg.Key == "" {
			msgBox(title, "No client key entered. Nothing was uploaded.", mbIconWarn)
			return
		}
	}

	p := &Payload{UserKey: cfg.Key, Restrictions: []Restriction{}}
	rcErr := errors.New("riot client not running")
	if rc := riotClient(); rc != nil {
		rcErr = readRiotClient(rc, p)
	}
	lcErr := errors.New("league client not running")
	if lc := leagueClient(); lc != nil {
		lcErr = readLeague(lc, p)
	}
	logf("riot client: %v | league client: %v | puuid=%q name=%s#%s champs=%d restrictions=%d", rcErr, lcErr, p.Puuid, p.GameName, p.TagLine, len(p.Champions), len(p.Restrictions))
	if lcErr != nil && strings.Contains(lcErr.Error(), "different accounts") {
		msgBox(title, "The Riot Client and League Client are logged into different accounts. Log out and log back in, then try again.", mbIconError)
		return
	}
	if p.Puuid == "" || (lcErr != nil && rcErr != nil) {
		msgBox(title, "Couldn't read the account.\n\nOpen League of Legends, log into the account, wait for the home screen, then run this again.", mbIconError)
		return
	}
	if lcErr != nil && len(p.Restrictions) == 0 {
		msgBox(title, "Only the Riot Client is open.\n\nLaunch League of Legends and wait for the home screen so champions, BE and rank can be read, then run this again.", mbIconWarn)
		return
	}

	res, status, err := upload(cfg, p)
	logf("upload: status=%d err=%v res=%v", status, err, res)
	if err != nil {
		msgBox(title, "Couldn't reach "+cfg.Server+".\n\n"+err.Error(), mbIconError)
		return
	}
	if status == 403 && strings.Contains(fmt.Sprint(res["error"]), "key") {
		cfg.Key = ""
		saveConfig(cfg) // ask again next time
		msgBox(title, "Your client key was rejected (wrong, regenerated, or no active subscription). Run this again to enter a new one.", mbIconError)
		return
	}
	if status == 404 && strings.Contains(fmt.Sprint(res["message"]), "Route") {
		msgBox(title, "The website doesn't have the upload feature yet.\n\nDeploy the latest EloHeaven server, then run this again.", mbIconError)
		return
	}
	if status != 200 {
		msg := fmt.Sprint(res["error"])
		if res["error"] == nil {
			msg = fmt.Sprintf("Server answered HTTP %d", status)
		}
		msgBox(title, "Upload failed: "+msg, mbIconError)
		return
	}
	saveConfig(cfg)

	lines := []string{"Uploaded successfully!", "", "Account: " + p.GameName + "#" + p.TagLine}
	if p.Champions != nil {
		lines = append(lines, fmt.Sprintf("Champions: %d", len(p.Champions)))
	}
	if p.BE != nil {
		lines = append(lines, fmt.Sprintf("Blue Essence: %d", *p.BE))
	}
	if p.Solo != nil && p.Solo.Placements > 0 {
		lines = append(lines, fmt.Sprintf("Solo/Duo: in placements (%d games left)", p.Solo.Placements))
	}
	if len(p.Restrictions) > 0 {
		lines = append(lines, "", "Problems:")
		for _, r := range p.Restrictions {
			lines = append(lines, "• "+r.Label)
		}
	}
	icon := uintptr(mbIconInfo)
	if len(p.Restrictions) > 0 {
		icon = mbIconWarn
	}
	msgBox(title, strings.Join(lines, "\n"), icon)
}
