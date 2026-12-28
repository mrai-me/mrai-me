package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type githubRepo struct {
	Name     string `json:"name"`
	Fork     bool   `json:"fork"`
	Private  bool   `json:"private"`
	PushedAt string `json:"pushed_at"`
	Size     int64  `json:"size"`
}

type privateRepo struct {
	Name      string `json:"name"`
	Fork      bool   `json:"fork"`
	DeployKey string `json:"deploy_key"`
}

type target struct {
	owner     string
	name      string
	private   bool
	fork      bool
	pushedAt  string
	sizeKB    int64
	deployKey string
}

func (t target) fullName() string   { return t.owner + "/" + t.name }
func (t target) maskedName() string { return maskRepoName(t.fullName()) }

const maskedRepoName = "******"

func maskRepoName(full string) string {
	if owner, _, ok := strings.Cut(full, "/"); ok {
		return owner + "/" + maskedRepoName
	}
	return maskedRepoName
}

func redactRepo(t target, text string) string {
	return strings.ReplaceAll(text, t.fullName(), t.maskedName())
}
func (t target) cloneURL() string {
	if t.private {
		return "git@github.com:" + t.fullName() + ".git"
	}
	return "https://github.com/" + t.fullName() + ".git"
}

type backupConfig struct {
	owner        string
	visibility   string
	includeForks bool
	force        bool
	repos        map[string]bool
	private      []privateRepo
	r2           r2Config
}

type state struct {
	Repo         string            `json:"repo"`
	Private      bool              `json:"private"`
	Fork         bool              `json:"fork"`
	Head         string            `json:"head,omitempty"`
	PushedAt     string            `json:"pushed_at,omitempty"`
	Refs         map[string]string `json:"refs,omitempty"`
	SizeKB       int64             `json:"size_kb"`
	LastBackupAt time.Time         `json:"last_backup_at"`
	BaseBundle   string            `json:"base_bundle,omitempty"`
	Increments   []string          `json:"increments,omitempty"`
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "restore" {
		if len(os.Args) != 4 {
			fmt.Fprintln(os.Stderr, "usage: backup restore <owner/repo> <destination>")
			os.Exit(2)
		}
		if err := runRestore(context.Background(), os.Args[2], os.Args[3]); err != nil {
			slog.Error("restore failed", "err", redactRepoArg(os.Args[2], err.Error()))
			os.Exit(1)
		}
		return
	}
	cfg, err := configFromEnv()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	if err := runBackup(context.Background(), cfg); err != nil {
		slog.Error("backup failed", "err", err)
		os.Exit(1)
	}
}

func r2ConfigFromEnv() (r2Config, error) {
	cfg := r2Config{
		accountID: strings.TrimSpace(os.Getenv("R2_ACCOUNT_ID")),
		bucket:    strings.TrimSpace(os.Getenv("R2_BUCKET")),
		accessKey: strings.TrimSpace(os.Getenv("R2_ACCESS_KEY_ID")),
		secretKey: strings.TrimSpace(os.Getenv("R2_SECRET_ACCESS_KEY")),
	}
	if cfg.accountID == "" || cfg.bucket == "" || cfg.accessKey == "" || cfg.secretKey == "" {
		return cfg, errors.New("missing R2_ACCOUNT_ID, R2_BUCKET, R2_ACCESS_KEY_ID or R2_SECRET_ACCESS_KEY")
	}
	return cfg, nil
}

func configFromEnv() (backupConfig, error) {
	r2cfg, err := r2ConfigFromEnv()
	if err != nil {
		return backupConfig{}, err
	}
	cfg := backupConfig{
		owner:        strings.TrimSpace(os.Getenv("BACKUP_OWNER")),
		visibility:   strings.TrimSpace(os.Getenv("BACKUP_VISIBILITY")),
		includeForks: parseBoolEnv("BACKUP_INCLUDE_FORKS", true),
		force:        parseBoolEnv("BACKUP_FORCE", false),
		repos:        map[string]bool{},
		r2:           r2cfg,
	}
	if cfg.owner == "" {
		cfg.owner = "mrai-me"
	}
	if cfg.visibility == "" {
		cfg.visibility = "all"
	}
	if cfg.visibility != "all" && cfg.visibility != "public" && cfg.visibility != "private" {
		return cfg, fmt.Errorf("BACKUP_VISIBILITY must be all, public or private, got %q", cfg.visibility)
	}
	for _, name := range strings.Split(os.Getenv("BACKUP_REPOS"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			cfg.repos[name] = true
		}
	}
	if raw := strings.TrimSpace(os.Getenv("BACKUP_PRIVATE_REPOS")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.private); err != nil {
			return cfg, fmt.Errorf("decode BACKUP_PRIVATE_REPOS: %w", err)
		}
	}
	return cfg, nil
}

func parseBoolEnv(name string, def bool) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return def
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return def
	}
	return parsed
}

func listPublicRepos(ctx context.Context, client *http.Client, owner string) ([]githubRepo, error) {
	var all []githubRepo
	for page := 1; ; page++ {
		url := fmt.Sprintf("https://api.github.com/users/%s/repos?per_page=100&type=owner&page=%d", owner, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "mrai-me-backup")
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("list public repos: %w", err)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("list public repos: status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if readErr != nil {
			return nil, fmt.Errorf("read public repos: %w", readErr)
		}
		var pageRepos []githubRepo
		if err := json.Unmarshal(body, &pageRepos); err != nil {
			return nil, fmt.Errorf("decode public repos: %w", err)
		}
		all = append(all, pageRepos...)
		if len(pageRepos) < 100 {
			break
		}
	}
	return all, nil
}

func targetsForConfig(ctx context.Context, client *http.Client, cfg backupConfig) ([]target, error) {
	var targets []target
	wantPublic := cfg.visibility != "private"
	wantPrivate := cfg.visibility != "public"
	if wantPublic {
		publicRepos, err := listPublicRepos(ctx, client, cfg.owner)
		if err != nil {
			return nil, err
		}
		for _, repo := range publicRepos {
			if repo.Private {
				continue
			}
			if cfg.includeForks || !repo.Fork {
				targets = append(targets, target{
					owner:    cfg.owner,
					name:     repo.Name,
					fork:     repo.Fork,
					pushedAt: repo.PushedAt,
					sizeKB:   repo.Size,
				})
			}
		}
	}
	if wantPrivate {
		for _, repo := range cfg.private {
			if repo.Name == "" {
				continue
			}
			if !cfg.includeForks && repo.Fork {
				continue
			}
			targets = append(targets, target{
				owner:     cfg.owner,
				name:      repo.Name,
				private:   true,
				fork:      repo.Fork,
				deployKey: repo.DeployKey,
			})
		}
	}
	if len(cfg.repos) > 0 {
		targets = slices.DeleteFunc(targets, func(t target) bool {
			return !cfg.repos[t.name] && !cfg.repos[t.fullName()]
		})
	}
	slices.SortFunc(targets, func(a, b target) int {
		return strings.Compare(a.fullName(), b.fullName())
	})
	return targets, nil
}

func fetchKnownHosts(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/meta", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "mrai-me-backup")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("github meta: %w", err)
	}
	defer resp.Body.Close()
	var meta struct {
		SSHKeys []string `json:"ssh_keys"`
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github meta: status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return "", fmt.Errorf("decode github meta: %w", err)
	}
	var lines []string
	for _, key := range meta.SSHKeys {
		if strings.HasPrefix(key, "ssh-") {
			lines = append(lines, "github.com "+key)
		}
	}
	if len(lines) == 0 {
		return "", errors.New("github meta returned no ssh keys")
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func runBackup(ctx context.Context, cfg backupConfig) error {
	apiClient := &http.Client{Timeout: 30 * time.Second}
	targets, err := targetsForConfig(ctx, apiClient, cfg)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		slog.Info("no repositories matched")
		return nil
	}
	needsPrivate := slices.ContainsFunc(targets, func(t target) bool { return t.private })
	knownHosts := ""
	if needsPrivate {
		knownHosts, err = fetchKnownHosts(ctx, apiClient)
		if err != nil {
			return err
		}
	}
	r2c := newR2Client(cfg.r2)
	var errs []error
	for _, t := range targets {
		if err := backupRepo(ctx, r2c, t, knownHosts, cfg.force); err != nil {
			msg := redactRepo(t, err.Error())
			slog.Error("repository backup failed", "repo", t.maskedName(), "err", msg)
			errs = append(errs, fmt.Errorf("%s: %s", t.maskedName(), msg))
		}
	}
	return errors.Join(errs...)
}

func stateKey(owner, repo string) string {
	return "state/" + owner + "/" + repo + ".json"
}

func intervalForSize(sizeKB int64) time.Duration {
	switch {
	case sizeKB <= 10*1024:
		return time.Hour
	case sizeKB <= 100*1024:
		return 23 * time.Hour
	case sizeKB <= 500*1024:
		return 71 * time.Hour
	default:
		return 167 * time.Hour
	}
}

func maxIncrementsForSize(sizeKB int64) int {
	switch {
	case sizeKB <= 10*1024:
		return 30
	case sizeKB <= 100*1024:
		return 14
	case sizeKB <= 500*1024:
		return 6
	default:
		return 4
	}
}

func loadState(ctx context.Context, r2c *r2Client, key string) (*state, error) {
	data, err := r2c.getObject(ctx, key)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("decode state: %w", err)
	}
	return &st, nil
}

func saveState(ctx context.Context, r2c *r2Client, key string, st *state) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := r2c.putBytes(ctx, key, data); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	return nil
}

func objectKeys(st *state) []string {
	if st == nil {
		return nil
	}
	var keys []string
	if st.BaseBundle != "" {
		keys = append(keys, st.BaseBundle)
	}
	keys = append(keys, st.Increments...)
	return keys
}

func backupRepo(ctx context.Context, r2c *r2Client, t target, knownHosts string, force bool) error {
	stKey := stateKey(t.owner, t.name)
	st, err := loadState(ctx, r2c, stKey)
	if err != nil {
		return err
	}

	if !force && st != nil {
		if t.private {
			refs, err := lsRemotePrivate(ctx, t, knownHosts)
			if err != nil {
				return err
			}
			if maps.Equal(st.Refs, refs) {
				slog.Info("unchanged", "repo", t.maskedName())
				return nil
			}
			if st.SizeKB > 0 && time.Since(st.LastBackupAt) < intervalForSize(st.SizeKB) {
				slog.Info("not due", "repo", t.maskedName(), "next_after", intervalForSize(st.SizeKB).String())
				return nil
			}
		} else {
			if st.PushedAt == t.pushedAt {
				slog.Info("unchanged", "repo", t.maskedName())
				return nil
			}
			sizeKB := t.sizeKB
			if sizeKB == 0 {
				sizeKB = st.SizeKB
			}
			if time.Since(st.LastBackupAt) < intervalForSize(sizeKB) {
				slog.Info("not due", "repo", t.maskedName(), "next_after", intervalForSize(sizeKB).String())
				return nil
			}
		}
	}

	tmpDir, err := os.MkdirTemp("", "mrai-backup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if t.private {
		if strings.TrimSpace(t.deployKey) == "" {
			return errors.New("missing deploy_key for private repository")
		}
		keyPath := filepath.Join(tmpDir, "deploy_key")
		knownHostsPath := filepath.Join(tmpDir, "known_hosts")
		if err := os.WriteFile(keyPath, []byte(strings.TrimSpace(t.deployKey)+"\n"), 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(knownHostsPath, []byte(knownHosts), 0o644); err != nil {
			return err
		}
		env = append(env, "GIT_SSH_COMMAND="+sshCommand(keyPath, knownHostsPath))
	}

	repoCtx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	mirrorDir := filepath.Join(tmpDir, "repo.git")
	if _, err := runGit(repoCtx, env, "clone", "--mirror", "--quiet", t.cloneURL(), mirrorDir); err != nil {
		return fmt.Errorf("clone: %w", err)
	}
	refs, err := mirrorRefs(repoCtx, env, mirrorDir)
	if err != nil {
		return err
	}
	head, _ := mirrorHead(repoCtx, env, mirrorDir)

	if !force && st != nil && maps.Equal(st.Refs, refs) {
		st.PushedAt = t.pushedAt
		if err := saveState(ctx, r2c, stKey, st); err != nil {
			return err
		}
		slog.Info("unchanged refs", "repo", t.maskedName())
		return nil
	}

	sizeKB := t.sizeKB
	if t.private || sizeKB == 0 {
		sizeKB = dirSizeKB(mirrorDir)
	}
	if sizeKB == 0 && st != nil {
		sizeKB = st.SizeKB
	}
	now := time.Now().UTC()
	newState := &state{
		Repo:         t.fullName(),
		Private:      t.private,
		Fork:         t.fork,
		Head:         head,
		PushedAt:     t.pushedAt,
		Refs:         refs,
		SizeKB:       sizeKB,
		LastBackupAt: now,
	}

	if len(refs) == 0 {
		oldKeys := objectKeys(st)
		if err := saveState(ctx, r2c, stKey, newState); err != nil {
			return err
		}
		deleteBundleKeys(ctx, r2c, oldKeys, t)
		slog.Info("empty repository recorded", "repo", t.maskedName())
		return nil
	}

	kind, bundlePath, oldTips, err := chooseBundle(repoCtx, env, mirrorDir, tmpDir, st, force, sizeKB)
	if err != nil {
		return err
	}
	if kind == "none" {
		newState.BaseBundle = st.BaseBundle
		newState.Increments = slices.Clone(st.Increments)
		if err := saveState(ctx, r2c, stKey, newState); err != nil {
			return err
		}
		slog.Info("refs updated", "repo", t.maskedName(), "refs", len(refs), "old_refs", len(oldTips))
		return nil
	}
	stamp := now.Format("20060102T150405Z")
	bundleKey := fmt.Sprintf("repos/%s/%s/bundles/%s-%s.bundle", t.owner, t.name, stamp, kind)
	uploadedBytes, err := r2c.putFile(ctx, bundleKey, bundlePath)
	if err != nil {
		return fmt.Errorf("upload bundle: %w", err)
	}

	oldKeys := objectKeys(st)
	if kind == "full" {
		newState.BaseBundle = bundleKey
	} else {
		newState.BaseBundle = st.BaseBundle
		newState.Increments = append(slices.Clone(st.Increments), bundleKey)
	}
	if err := saveState(ctx, r2c, stKey, newState); err != nil {
		return err
	}
	if kind == "full" {
		oldKeys = slices.DeleteFunc(oldKeys, func(k string) bool { return k == bundleKey })
		deleteBundleKeys(ctx, r2c, oldKeys, t)
	}
	slog.Info("backed up", "repo", t.maskedName(), "kind", kind,
		"bytes", uploadedBytes, "increments", len(newState.Increments), "old_refs", len(oldTips))
	return nil
}

func chooseBundle(ctx context.Context, env []string, mirrorDir, tmpDir string, st *state, force bool, sizeKB int64) (kind, path string, oldTips []string, err error) {
	kind = "full"
	if !force && st != nil && st.BaseBundle != "" && len(st.Refs) > 0 {
		oldTips = uniqueTips(st.Refs)
		needFull := false
		for _, sha := range oldTips {
			if _, err := runGit(ctx, env, "-C", mirrorDir, "cat-file", "-e", sha); err != nil {
				needFull = true
				break
			}
		}
		if !needFull {
			hasNew, err := hasNewObjects(ctx, env, mirrorDir, oldTips)
			if err == nil && !hasNew {
				return "none", "", oldTips, nil
			}
			if err == nil && len(st.Increments)+1 < maxIncrementsForSize(sizeKB) {
				kind = "inc"
			}
		}
	}
	path = filepath.Join(tmpDir, kind+".bundle")
	if err := createBundle(ctx, env, mirrorDir, path, oldTips, kind == "full"); err != nil {
		if kind == "full" {
			return "", "", nil, err
		}
		kind = "full"
		path = filepath.Join(tmpDir, "full.bundle")
		if err := createBundle(ctx, env, mirrorDir, path, nil, true); err != nil {
			return "", "", nil, err
		}
	}
	return kind, path, oldTips, nil
}

func uniqueTips(refs map[string]string) []string {
	seen := make(map[string]bool, len(refs))
	var tips []string
	for _, sha := range refs {
		if !seen[sha] {
			seen[sha] = true
			tips = append(tips, sha)
		}
	}
	slices.Sort(tips)
	return tips
}

func hasNewObjects(ctx context.Context, env []string, mirrorDir string, oldTips []string) (bool, error) {
	args := []string{"-C", mirrorDir, "rev-list", "--objects", "--all", "--not"}
	args = append(args, oldTips...)
	out, err := runGit(ctx, env, args...)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

func createBundle(ctx context.Context, env []string, mirrorDir, path string, oldTips []string, full bool) error {
	args := []string{"-C", mirrorDir, "bundle", "create", path, "--all"}
	if !full {
		args = append(args, "--not")
		args = append(args, oldTips...)
	}
	if _, err := runGit(ctx, env, args...); err != nil {
		return fmt.Errorf("create bundle: %w", err)
	}
	return nil
}

func deleteBundleKeys(ctx context.Context, r2c *r2Client, keys []string, t target) {
	for _, key := range keys {
		if key == "" {
			continue
		}
		if err := r2c.deleteObject(ctx, key); err != nil {
			slog.Warn("delete old bundle failed", "key", redactRepo(t, key), "err", redactRepo(t, err.Error()))
		}
	}
}

func redactRepoArg(repoArg, text string) string {
	if !strings.Contains(repoArg, "/") {
		repoArg = "mrai-me/" + repoArg
	}
	parts := strings.SplitN(repoArg, "/", 2)
	return strings.ReplaceAll(text, parts[0]+"/"+parts[1], maskRepoName(parts[0]+"/"+parts[1]))
}

func lsRemotePrivate(ctx context.Context, t target, knownHosts string) (map[string]string, error) {
	tmpDir, err := os.MkdirTemp("", "mrai-ls-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	keyPath := filepath.Join(tmpDir, "deploy_key")
	knownHostsPath := filepath.Join(tmpDir, "known_hosts")
	if err := os.WriteFile(keyPath, []byte(strings.TrimSpace(t.deployKey)+"\n"), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(knownHostsPath, []byte(knownHosts), 0o644); err != nil {
		return nil, err
	}
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND="+sshCommand(keyPath, knownHostsPath))
	lsCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := runGit(lsCtx, env, "ls-remote", "--refs", t.cloneURL())
	if err != nil {
		return nil, fmt.Errorf("ls-remote: %w", err)
	}
	refs := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		refs[ref] = sha
	}
	return refs, nil
}

func mirrorRefs(ctx context.Context, env []string, mirrorDir string) (map[string]string, error) {
	out, err := runGit(ctx, env, "-C", mirrorDir, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, err
	}
	refs := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(line, " ")
		if ok && sha != "" && ref != "" {
			refs[ref] = sha
		}
	}
	return refs, nil
}

func mirrorHead(ctx context.Context, env []string, mirrorDir string) (string, error) {
	out, err := runGit(ctx, env, "-C", mirrorDir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func runGit(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func sshCommand(keyPath, knownHostsPath string) string {
	return "ssh -i " + shellQuote(keyPath) +
		" -o IdentitiesOnly=yes" +
		" -o StrictHostKeyChecking=yes" +
		" -o UserKnownHostsFile=" + shellQuote(knownHostsPath) +
		" -o LogLevel=ERROR"
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func dirSizeKB(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err == nil {
			total += info.Size()
		}
		return nil
	})
	return (total + 1023) / 1024
}

func runRestore(ctx context.Context, repoArg, dest string) error {
	owner, name := "mrai-me", repoArg
	if strings.Contains(repoArg, "/") {
		parts := strings.SplitN(repoArg, "/", 2)
		owner, name = parts[0], parts[1]
	}
	if name == "" {
		return errors.New("missing repository name")
	}
	r2cfg, err := r2ConfigFromEnv()
	if err != nil {
		return err
	}
	r2c := newR2Client(r2cfg)
	st, err := loadState(ctx, r2c, stateKey(owner, name))
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("no backup state for %s/%s", owner, name)
	}
	if entries, err := os.ReadDir(dest); err == nil && len(entries) > 0 {
		return fmt.Errorf("destination %s is not empty", dest)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmpDir, err := os.MkdirTemp("", "mrai-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if st.BaseBundle == "" {
		if _, err := runGit(ctx, env, "init", "--bare", "--quiet", dest); err != nil {
			return err
		}
	} else {
		basePath := filepath.Join(tmpDir, "base.bundle")
		if err := r2c.downloadObject(ctx, st.BaseBundle, basePath); err != nil {
			return fmt.Errorf("download base bundle: %w", err)
		}
		if _, err := runGit(ctx, env, "clone", "--mirror", "--quiet", basePath, dest); err != nil {
			return fmt.Errorf("clone base bundle: %w", err)
		}
		for i, key := range st.Increments {
			incPath := filepath.Join(tmpDir, fmt.Sprintf("inc-%d.bundle", i))
			if err := r2c.downloadObject(ctx, key, incPath); err != nil {
				return fmt.Errorf("download increment %s: %w", key, err)
			}
			if _, err := runGit(ctx, env, "-C", dest, "fetch", "--quiet", "--update-head-ok", incPath, "+refs/*:refs/*"); err != nil {
				return fmt.Errorf("apply increment %s: %w", key, err)
			}
		}
	}

	out, err := runGit(ctx, env, "-C", dest, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return err
	}
	for _, ref := range strings.Split(out, "\n") {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if _, ok := st.Refs[ref]; !ok {
			if _, err := runGit(ctx, env, "-C", dest, "update-ref", "-d", ref); err != nil {
				return err
			}
		}
	}
	refNames := make([]string, 0, len(st.Refs))
	for ref := range st.Refs {
		refNames = append(refNames, ref)
	}
	slices.Sort(refNames)
	for _, ref := range refNames {
		if _, err := runGit(ctx, env, "-C", dest, "update-ref", ref, st.Refs[ref]); err != nil {
			return fmt.Errorf("set %s: %w", ref, err)
		}
	}
	if st.Head != "" {
		if _, err := runGit(ctx, env, "-C", dest, "symbolic-ref", "HEAD", st.Head); err != nil {
			return err
		}
	}
	slog.Info("restored", "repo", maskRepoName(st.Repo), "destination", dest, "refs", len(st.Refs))
	return nil
}
