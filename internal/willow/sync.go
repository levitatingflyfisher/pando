package willow

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SyncResult holds counts and converged state returned by any room sync transport.
type SyncResult struct {
	Digest            string   `json:"digest"`
	Heads             []string `json:"heads"`
	PulledEvents      int      `json:"pulled_events"`
	PulledSummaries   int      `json:"pulled_summaries"`
	PushedEvents      int      `json:"pushed_events"`
	PushedSummaries   int      `json:"pushed_summaries"`
	QuarantinedEvents int      `json:"quarantined_events"`
	RejectedEvents    int      `json:"rejected_events"`
	RejectedSummaries int      `json:"rejected_summaries"`
	RoomID            string   `json:"room_id"`
	Transport         string   `json:"transport"`
}

func validateGitURL(repoURLOrPath string) (string, error) {
	if strings.ContainsAny(repoURLOrPath, "\n\r\x00") {
		return "", roomErrCoded("invalid_remote", "", "refusing git remote with control characters")
	}
	trimmed := strings.TrimSpace(repoURLOrPath)
	if trimmed == "" {
		return "", roomErrCoded("invalid_remote", "", "git remote must be a non-empty URL or path")
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", roomErrCoded("invalid_remote", "", "refusing git remote %q: leading '-' is not allowed", trimmed)
	}
	low := strings.ToLower(trimmed)
	if strings.HasPrefix(low, "ext::") || strings.HasPrefix(low, "fd::") {
		return "", roomErrCoded("invalid_remote", "", "refusing git remote %q: ext:: and fd:: transports are not allowed", trimmed)
	}
	if _, err := os.Stat(trimmed); err == nil {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return resolveExistingPrefix(abs), nil
		}
	}
	return trimmed, nil
}

func validateBranch(branch string) (string, error) {
	if !branchRe.MatchString(branch) ||
		strings.Contains(branch, "..") ||
		strings.HasSuffix(branch, ".lock") ||
		strings.HasSuffix(branch, "/") ||
		strings.Contains(branch, "//") {
		return "", roomErrCoded("invalid_branch", "", "invalid git branch name %q", branch)
	}
	return branch, nil
}

// SyncDir performs bidirectional sync between two room directories with full BFT validation.
func SyncDir(localRoomDir, remoteRoomDir string) (SyncResult, error) {
	localRoom, err := LoadRoom(localRoomDir)
	if err != nil {
		return SyncResult{}, err
	}
	rid := localRoom.RoomID

	remoteEventsDir := filepath.Join(remoteRoomDir, "events")
	remoteSummariesDir := filepath.Join(remoteRoomDir, "summaries")
	if err := os.MkdirAll(remoteEventsDir, 0o700); err != nil {
		return SyncResult{}, roomErr("mkdir remote events: %v", err)
	}
	if err := os.MkdirAll(remoteSummariesDir, 0o700); err != nil {
		return SyncResult{}, roomErr("mkdir remote summaries: %v", err)
	}

	remoteMeta := filepath.Join(remoteRoomDir, "room.json")
	if _, err := os.Stat(remoteMeta); err == nil {
		remoteRID, err := readRoomID(remoteRoomDir)
		if err != nil {
			return SyncResult{}, err
		}
		if remoteRID != rid {
			return SyncResult{}, roomErrCoded("room_mismatch", "", "remote room_id %q does not match local %q", remoteRID, rid)
		}
	} else {
		localMeta, err := readRoomMeta(localRoomDir)
		if err != nil {
			return SyncResult{}, err
		}
		// Never leak local remote/auth_token secrets into a shared directory's room.json.
		versionVal, ok := localMeta["version"]
		if !ok || versionVal == nil {
			versionVal = RoomVersion
		}
		createdVal, ok := localMeta["created_ms"]
		if !ok || createdVal == nil {
			createdVal = time.Now().UnixMilli()
		}
		publicMeta := map[string]any{
			"version":    versionVal,
			"room_id":    rid,
			"created_ms": createdVal,
		}
		if err := atomicWriteJSON(remoteMeta, publicMeta); err != nil {
			return SyncResult{}, err
		}
	}

	beforeEvents := mapKeysSet(localRoom.Delivered)
	beforeSummaries := mapKeysSet(localRoom.Summaries)
	beforeRejEv := mapKeysSet(localRoom.Rejected)
	beforeRejSum := mapKeysSet(localRoom.RejectedSummaries)

	remoteEventFiles, err := sortedJSONFiles(remoteEventsDir)
	if err != nil {
		return SyncResult{}, roomErr("list remote events: %v", err)
	}
	for _, fp := range remoteEventFiles {
		stem := fileStem(fp)
		if _, have := localRoom.Delivered[stem]; have {
			continue
		}
		data, rerr := os.ReadFile(fp)
		if rerr != nil {
			localRoom.Rejected[stem] = fmt.Sprintf("invalid JSON: %v", rerr)
			continue
		}
		raw, jerr := decodeJSONUseNumber(data)
		if jerr != nil {
			localRoom.Rejected[stem] = fmt.Sprintf("invalid JSON: %v", jerr)
			continue
		}
		localRoom.IngestRawEvent(raw, stem)
	}

	pulledEvents := 0
	newEventIDs := sortedDiffKeys(localRoom.Delivered, beforeEvents)
	for _, eid := range newEventIDs {
		if _, err := PersistEvent(localRoomDir, localRoom.Delivered[eid]); err != nil {
			return SyncResult{}, err
		}
		pulledEvents++
	}

	remoteSummaryFiles, err := sortedJSONFiles(remoteSummariesDir)
	if err != nil {
		return SyncResult{}, roomErr("list remote summaries: %v", err)
	}
	for _, fp := range remoteSummaryFiles {
		stem := fileStem(fp)
		if _, have := localRoom.Summaries[stem]; have {
			continue
		}
		data, rerr := os.ReadFile(fp)
		if rerr != nil {
			localRoom.RejectedSummaries[stem] = fmt.Sprintf("invalid JSON: %v", rerr)
			continue
		}
		raw, jerr := decodeJSONUseNumber(data)
		if jerr != nil {
			localRoom.RejectedSummaries[stem] = fmt.Sprintf("invalid JSON: %v", jerr)
			continue
		}
		localRoom.IngestRawSummary(raw, stem)
	}

	pulledSummaries := 0
	newSummaryIDs := sortedDiffKeys(localRoom.Summaries, beforeSummaries)
	for _, sid := range newSummaryIDs {
		if _, err := PersistSummary(localRoomDir, localRoom.Summaries[sid]); err != nil {
			return SyncResult{}, err
		}
		pulledSummaries++
	}

	pushedEvents := 0
	for _, eid := range sortedKeys(localRoom.Delivered) {
		target := filepath.Join(remoteEventsDir, eid+".json")
		if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
			if err := atomicWriteJSON(target, localRoom.Delivered[eid].ToMap()); err != nil {
				return SyncResult{}, err
			}
			pushedEvents++
		}
	}

	pushedSummaries := 0
	for _, sid := range sortedKeys(localRoom.Summaries) {
		target := filepath.Join(remoteSummariesDir, sid+".json")
		if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
			if err := atomicWriteJSON(target, localRoom.Summaries[sid].ToMap()); err != nil {
				return SyncResult{}, err
			}
			pushedSummaries++
		}
	}

	return SyncResult{
		RoomID:            rid,
		Transport:         "dir",
		PulledEvents:      pulledEvents,
		PushedEvents:      pushedEvents,
		PulledSummaries:   pulledSummaries,
		PushedSummaries:   pushedSummaries,
		RejectedEvents:    len(sortedDiffKeys(localRoom.Rejected, beforeRejEv)),
		RejectedSummaries: len(sortedDiffKeys(localRoom.RejectedSummaries, beforeRejSum)),
		QuarantinedEvents: len(localRoom.Quarantine),
		Digest:            localRoom.Digest(),
		Heads:             localRoom.Heads(),
	}, nil
}

func mapKeysSet[V any](m map[string]V) map[string]struct{} {
	out := make(map[string]struct{}, len(m))
	for k := range m {
		out[k] = struct{}{}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedDiffKeys[V any](cur map[string]V, before map[string]struct{}) []string {
	var out []string
	for k := range cur {
		if _, ok := before[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func cleanGitEnv(ceilingDir string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_ALLOW_PROTOCOL=https:http:ssh:git:file")
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	if ceilingDir != "" {
		if abs, err := filepath.Abs(ceilingDir); err == nil {
			env = append(env, "GIT_CEILING_DIRECTORIES="+resolveExistingPrefix(abs))
		}
	}
	return env
}

type gitOutput struct {
	stdout string
	stderr string
	code   int
}

func runGit(cwd string, args []string, ceilingDir string) (gitOutput, error) {
	fullArgs := make([]string, 0, len(args)+2)
	if cwd != "" {
		fullArgs = append(fullArgs, "-C", cwd)
	}
	fullArgs = append(fullArgs, args...)
	cmd := exec.Command("git", fullArgs...)
	cmd.Env = cleanGitEnv(ceilingDir)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	res := gitOutput{
		stdout: outBuf.String(),
		stderr: errBuf.String(),
		code:   0,
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.code = exitErr.ExitCode()
		} else {
			res.code = -1
		}
		return res, err
	}
	return res, nil
}

func gitIdentityArgs(cacheDir, ceilingDir string) []string {
	nameRes, nameErr := runGit(cacheDir, []string{"config", "user.name"}, ceilingDir)
	emailRes, emailErr := runGit(cacheDir, []string{"config", "user.email"}, ceilingDir)
	var args []string
	if nameErr != nil || strings.TrimSpace(nameRes.stdout) == "" {
		args = append(args, "-c", "user.name=Pando Willow")
	}
	if emailErr != nil || strings.TrimSpace(emailRes.stdout) == "" {
		args = append(args, "-c", "user.email=willow@pando.local")
	}
	return args
}

// SyncGit syncs a Willow room over any Git remote (GitHub, GitLab, or bare repo).
func SyncGit(localRoomDir, repoURLOrPath, branch string, maxPushRetries int) (SyncResult, error) {
	localAbs, err := filepath.Abs(localRoomDir)
	if err != nil {
		return SyncResult{}, roomErr("resolve local room dir: %v", err)
	}
	localPath := resolveExistingPrefix(localAbs)
	rid, err := readRoomID(localPath)
	if err != nil {
		return SyncResult{}, err
	}
	remote, err := validateGitURL(repoURLOrPath)
	if err != nil {
		return SyncResult{}, err
	}
	if branch == "" {
		branch = "main"
	}
	br, err := validateBranch(branch)
	if err != nil {
		return SyncResult{}, err
	}
	if maxPushRetries <= 0 {
		maxPushRetries = 4
	}

	cacheDir := filepath.Join(localPath, ".sync-git")
	ceiling := localPath

	if _, err := os.Stat(filepath.Join(cacheDir, ".git")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			return SyncResult{}, roomErr("mkdir git cache: %v", err)
		}
		cloneRes, cloneErr := runGit("", []string{"clone", "--origin", "origin", "--", remote, cacheDir}, "")
		if cloneErr != nil {
			msg := strings.TrimSpace(cloneRes.stderr)
			if msg == "" {
				msg = strings.TrimSpace(cloneRes.stdout)
			}
			if msg == "" {
				msg = cloneErr.Error()
			}
			return SyncResult{}, roomErr("git clone failed: %s", msg)
		}
	} else {
		if setRes, setErr := runGit(cacheDir, []string{"remote", "set-url", "origin", "--", remote}, ceiling); setErr != nil {
			return SyncResult{}, roomErr("git remote set-url failed: %s", strings.TrimSpace(setRes.stderr))
		}
	}

	cleanWorktreeExceptGit := func() error {
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			return roomErr("read git cache dir: %v", err)
		}
		for _, entry := range entries {
			if entry.Name() == ".git" {
				continue
			}
			if err := os.RemoveAll(filepath.Join(cacheDir, entry.Name())); err != nil {
				return roomErr("clean git worktree entry %s: %v", entry.Name(), err)
			}
		}
		return nil
	}

	checkoutRemoteOrOrphan := func() error {
		fetchRes, fetchErr := runGit(cacheDir, []string{"fetch", "origin", "--", br}, ceiling)
		remoteBranchExists := fetchErr == nil
		if !remoteBranchExists {
			lsRes, lsErr := runGit(cacheDir, []string{"ls-remote", "--heads", "origin", "refs/heads/" + br}, ceiling)
			if lsErr != nil {
				msg := strings.TrimSpace(fetchRes.stderr)
				if msg == "" {
					msg = strings.TrimSpace(fetchRes.stdout)
				}
				if msg == "" {
					msg = strings.TrimSpace(lsRes.stderr)
				}
				if msg == "" {
					msg = fetchErr.Error()
				}
				return roomErr("git fetch failed: %s", msg)
			}
			if strings.TrimSpace(lsRes.stdout) != "" {
				if strings.Contains(strings.ToLower(fetchRes.stderr), "couldn't find remote ref") {
					retryRes, retryErr := runGit(cacheDir, []string{"fetch", "origin", "--", br}, ceiling)
					if retryErr == nil {
						remoteBranchExists = true
					} else {
						msg := strings.TrimSpace(retryRes.stderr)
						if msg == "" {
							msg = strings.TrimSpace(retryRes.stdout)
						}
						if msg == "" {
							msg = retryErr.Error()
						}
						return roomErr("git fetch failed: %s", msg)
					}
				} else {
					msg := strings.TrimSpace(fetchRes.stderr)
					if msg == "" {
						msg = strings.TrimSpace(fetchRes.stdout)
					}
					if msg == "" {
						msg = fetchErr.Error()
					}
					return roomErr("git fetch failed: %s", msg)
				}
			}
		}

		if remoteBranchExists {
			ref := "refs/remotes/origin/" + br
			if _, verifyErr := runGit(cacheDir, []string{"rev-parse", "--verify", ref}, ceiling); verifyErr != nil {
				if _, fhErr := runGit(cacheDir, []string{"rev-parse", "--verify", "FETCH_HEAD"}, ceiling); fhErr != nil {
					return roomErr("git fetch succeeded but ref %s is missing", ref)
				}
				ref = "FETCH_HEAD"
			}
			if coRes, coErr := runGit(cacheDir, []string{"checkout", "-f", "-B", br, ref}, ceiling); coErr != nil {
				msg := strings.TrimSpace(coRes.stderr)
				if msg == "" {
					msg = strings.TrimSpace(coRes.stdout)
				}
				return roomErr("git checkout failed: %s", msg)
			}
			return nil
		}

		_, _ = runGit(cacheDir, []string{"update-ref", "-d", "refs/remotes/origin/" + br}, ceiling)
		_, _ = runGit(cacheDir, []string{"update-ref", "-d", "refs/heads/" + br}, ceiling)
		if orphanRes, orphanErr := runGit(cacheDir, []string{"checkout", "--orphan", br}, ceiling); orphanErr != nil {
			msg := strings.TrimSpace(orphanRes.stderr)
			if msg == "" {
				msg = strings.TrimSpace(orphanRes.stdout)
			}
			return roomErr("git checkout --orphan failed: %s", msg)
		}
		if rmRes, rmErr := runGit(cacheDir, []string{"rm", "-rf", "--cached", "--ignore-unmatch", "."}, ceiling); rmErr != nil {
			msg := strings.TrimSpace(rmRes.stderr)
			if msg == "" {
				msg = strings.TrimSpace(rmRes.stdout)
			}
			return roomErr("git rm --cached failed: %s", msg)
		}
		if err := cleanWorktreeExceptGit(); err != nil {
			return err
		}
		return nil
	}

	if err := checkoutRemoteOrOrphan(); err != nil {
		return SyncResult{}, err
	}

	var (
		totalPulledEv  int
		totalPushedEv  int
		totalPulledSum int
		totalPushedSum int
		totalRejEv     int
		totalRejSum    int
		lastRes        *SyncResult
	)

	for attempt := 0; attempt < maxPushRetries; attempt++ {
		gitRoomPath := filepath.Join(cacheDir, "rooms", rid)
		res, err := SyncDir(localPath, gitRoomPath)
		if err != nil {
			return SyncResult{}, err
		}
		resCopy := res
		lastRes = &resCopy
		totalPulledEv += res.PulledEvents
		totalPulledSum += res.PulledSummaries
		totalRejEv += res.RejectedEvents
		totalRejSum += res.RejectedSummaries

		relRoom := "rooms/" + rid
		if addRes, addErr := runGit(cacheDir, []string{"add", "--", relRoom}, ceiling); addErr != nil {
			return SyncResult{}, roomErr("git add failed: %s", strings.TrimSpace(addRes.stderr))
		}
		statusRes, statusErr := runGit(cacheDir, []string{"status", "--porcelain", "--", relRoom}, ceiling)
		if statusErr != nil {
			return SyncResult{}, roomErr("git status failed: %s", strings.TrimSpace(statusRes.stderr))
		}
		if strings.TrimSpace(statusRes.stdout) == "" {
			totalPushedEv = 0
			totalPushedSum = 0
			break
		}

		idArgs := gitIdentityArgs(cacheDir, ceiling)
		msg := fmt.Sprintf("willow(%s): sync %d event(s), %d summary(s)", rid, res.PushedEvents, res.PushedSummaries)
		commitArgs := append(idArgs, "commit", "-m", msg)
		commitRes, commitErr := runGit(cacheDir, commitArgs, ceiling)
		if commitErr != nil {
			errMsg := strings.TrimSpace(commitRes.stderr)
			if errMsg == "" {
				errMsg = strings.TrimSpace(commitRes.stdout)
			}
			return SyncResult{}, roomErr("git commit failed: %s", errMsg)
		}

		pushRes, pushErr := runGit(cacheDir, []string{"push", "origin", "HEAD:refs/heads/" + br}, ceiling)
		if pushErr == nil {
			totalPushedEv = res.PushedEvents
			totalPushedSum = res.PushedSummaries
			break
		}
		if attempt+1 >= maxPushRetries {
			errMsg := strings.TrimSpace(pushRes.stderr)
			if errMsg == "" {
				errMsg = strings.TrimSpace(pushRes.stdout)
			}
			return SyncResult{}, roomErr("git push failed after %d attempts: %s", maxPushRetries, errMsg)
		}
		if err := checkoutRemoteOrOrphan(); err != nil {
			return SyncResult{}, err
		}
	}

	finalRoom, err := LoadRoom(localPath)
	if err != nil {
		return SyncResult{}, err
	}
	quarantined := len(finalRoom.Quarantine)
	if lastRes != nil {
		quarantined = lastRes.QuarantinedEvents
	}
	return SyncResult{
		RoomID:            rid,
		Transport:         "git",
		PulledEvents:      totalPulledEv,
		PushedEvents:      totalPushedEv,
		PulledSummaries:   totalPulledSum,
		PushedSummaries:   totalPushedSum,
		RejectedEvents:    totalRejEv,
		RejectedSummaries: totalRejSum,
		QuarantinedEvents: quarantined,
		Digest:            finalRoom.Digest(),
		Heads:             finalRoom.Heads(),
	}, nil
}

// ParseSSHTarget parses and strictly validates a [user@]host:/remote/path SSH target.
func ParseSSHTarget(sshTarget string) (string, string, error) {
	if !strings.Contains(sshTarget, ":") {
		return "", "", roomErrCoded("invalid_remote", "", "invalid SSH target %q: expected [user@]host:/path", sshTarget)
	}
	if strings.ContainsAny(sshTarget, "\n\r\x00") {
		return "", "", roomErrCoded("invalid_remote", "", "invalid SSH target: control characters are not allowed")
	}
	hostSpec, remotePath, _ := strings.Cut(sshTarget, ":")
	if !sshHostRe.MatchString(hostSpec) {
		return "", "", roomErrCoded("invalid_remote", "", "invalid SSH host %q", hostSpec)
	}
	if remotePath == "" || strings.HasPrefix(remotePath, "-") {
		return "", "", roomErrCoded("invalid_remote", "", "invalid SSH remote path %q", remotePath)
	}
	for _, part := range strings.Split(remotePath, "/") {
		if part == ".." {
			return "", "", roomErrCoded("invalid_remote", "", "invalid SSH remote path %q: '..' is not allowed", remotePath)
		}
	}
	return hostSpec, remotePath, nil
}

func shlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '@' || c == '%' || c == '+' || c == '=' || c == ':' || c == ',' || c == '.' || c == '/' || c == '-') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// BuildSSHMkdirCmd builds safe argv for creating remote room directories over SSH.
func BuildSSHMkdirCmd(sshTarget, roomID string) ([]string, error) {
	hostSpec, remotePath, err := ParseSSHTarget(sshTarget)
	if err != nil {
		return nil, err
	}
	rid, err := ValidateRoomName(roomID)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(remotePath, "/") + "/rooms/" + rid
	remoteCmd := fmt.Sprintf("mkdir -p -- %s %s", shlexQuote(base+"/events"), shlexQuote(base+"/summaries"))
	return []string{"ssh", "-o", "BatchMode=yes", "--", hostSpec, remoteCmd}, nil
}

// BuildRsyncPullCmd builds safe argv for pulling remote room files into a staging directory.
func BuildRsyncPullCmd(sshTarget, roomID, stagingDir string) ([]string, error) {
	hostSpec, remotePath, err := ParseSSHTarget(sshTarget)
	if err != nil {
		return nil, err
	}
	rid, err := ValidateRoomName(roomID)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(remotePath, "/") + "/rooms/" + rid
	return []string{
		"rsync",
		"-az",
		"-e",
		"ssh -o BatchMode=yes",
		"--",
		fmt.Sprintf("%s:%s/", hostSpec, base),
		strings.TrimRight(stagingDir, "/") + "/",
	}, nil
}

// BuildRsyncPushCmd builds safe argv for pushing verified room files to an SSH remote.
func BuildRsyncPushCmd(localRoomDir, sshTarget, roomID string) ([]string, error) {
	hostSpec, remotePath, err := ParseSSHTarget(sshTarget)
	if err != nil {
		return nil, err
	}
	rid, err := ValidateRoomName(roomID)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(remotePath, "/") + "/rooms/" + rid
	return []string{
		"rsync",
		"-az",
		"-e",
		"ssh -o BatchMode=yes",
		"--include=room.json",
		"--include=events/",
		"--include=events/*.json",
		"--include=summaries/",
		"--include=summaries/*.json",
		"--exclude=*",
		"--",
		strings.TrimRight(localRoomDir, "/") + "/",
		fmt.Sprintf("%s:%s/", hostSpec, base),
	}, nil
}

func runCommandCapture(argv []string) (string, string, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// SyncSSH syncs a Willow room over SSH + rsync with full BFT validation on ingest.
func SyncSSH(localRoomDir, sshTarget string) (SyncResult, error) {
	localAbs, err := filepath.Abs(localRoomDir)
	if err != nil {
		return SyncResult{}, roomErr("resolve local room dir: %v", err)
	}
	localPath := resolveExistingPrefix(localAbs)
	rid, err := readRoomID(localPath)
	if err != nil {
		return SyncResult{}, err
	}
	if _, _, err := ParseSSHTarget(sshTarget); err != nil {
		return SyncResult{}, err
	}

	mkdirCmd, err := BuildSSHMkdirCmd(sshTarget, rid)
	if err != nil {
		return SyncResult{}, err
	}
	if out, errOut, err := runCommandCapture(mkdirCmd); err != nil {
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = strings.TrimSpace(out)
		}
		if msg == "" {
			msg = err.Error()
		}
		return SyncResult{}, roomErr("ssh mkdir failed: %s", msg)
	}

	staging, err := os.MkdirTemp("", "pando-willow-ssh-*")
	if err != nil {
		return SyncResult{}, roomErr("create staging dir: %v", err)
	}
	defer os.RemoveAll(staging)

	pullCmd, err := BuildRsyncPullCmd(sshTarget, rid, staging)
	if err != nil {
		return SyncResult{}, err
	}
	if out, errOut, err := runCommandCapture(pullCmd); err != nil {
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = strings.TrimSpace(out)
		}
		if msg == "" {
			msg = err.Error()
		}
		return SyncResult{}, roomErr("rsync pull failed: %s", msg)
	}

	res, err := SyncDir(localPath, staging)
	if err != nil {
		return SyncResult{}, err
	}

	pushCmd, err := BuildRsyncPushCmd(localPath, sshTarget, rid)
	if err != nil {
		return SyncResult{}, err
	}
	if out, errOut, err := runCommandCapture(pushCmd); err != nil {
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = strings.TrimSpace(out)
		}
		if msg == "" {
			msg = err.Error()
		}
		return SyncResult{}, roomErr("rsync push failed: %s", msg)
	}

	res.Transport = "ssh"
	return res, nil
}

func validateHTTPURL(baseURL string) (string, error) {
	if strings.ContainsAny(baseURL, "\n\r\x00") {
		return "", roomErrCoded("invalid_remote", "", "HTTP URL must not contain control characters")
	}
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return "", roomErrCoded("invalid_remote", "", "HTTP URL must be non-empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", roomErrCoded("invalid_remote", "", "invalid HTTP URL %q: expected http:// or https:// host:port", baseURL)
	}
	return strings.TrimRight(trimmed, "/"), nil
}

// ParseBindAddress parses host:port or [ipv6]:port into host and port.
func ParseBindAddress(bind string) (string, int, error) {
	raw := strings.TrimSpace(bind)
	if raw == "" || !strings.Contains(raw, ":") {
		return "", 0, roomErr("invalid bind address %q: expected host:port", bind)
	}
	var host, portStr string
	if strings.HasPrefix(raw, "[") {
		end := strings.Index(raw, "]")
		if end == -1 || end+2 > len(raw) || raw[end+1] != ':' {
			return "", 0, roomErr("invalid IPv6 bind address %q", bind)
		}
		host = raw[1:end]
		portStr = raw[end+2:]
	} else {
		idx := strings.LastIndex(raw, ":")
		host = raw[:idx]
		portStr = raw[idx+1:]
	}
	if host == "" {
		return "", 0, roomErr("invalid bind host in %q", bind)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, roomErr("invalid bind port in %q", bind)
	}
	if port < 0 || port > 65535 {
		return "", 0, roomErr("bind port out of range: %d", port)
	}
	return host, port, nil
}

func httpRequestJSONStatus(client *http.Client, targetURL, method string, payload any, token string) (int, map[string]any, error) {
	var bodyReader io.Reader
	if payload != nil {
		canon, err := CanonicalJSON(payload)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = strings.NewReader(canon)
	}
	req, err := http.NewRequest(method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, roomErr("build HTTP request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, roomErr("HTTP connection error for %s: %v", targetURL, err)
	}
	defer resp.Body.Close()

	limited := io.LimitReader(resp.Body, MaxHTTPBodyBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return resp.StatusCode, nil, roomErr("read HTTP response from %s: %v", targetURL, err)
	}
	if len(raw) > MaxHTTPBodyBytes {
		return resp.StatusCode, nil, roomErrCoded("payload_too_large", "", "HTTP response exceeded 16 MiB size cap")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return resp.StatusCode, map[string]any{}, nil
	}
	decoded, err := decodeJSONUseNumber(trimmed)
	if err != nil {
		if resp.StatusCode >= 400 {
			snippet := trimmed
			if len(snippet) > 4096 {
				snippet = snippet[:4096]
			}
			return resp.StatusCode, map[string]any{"ok": false, "error": string(snippet)}, nil
		}
		return resp.StatusCode, nil, roomErr("invalid JSON response from %s: %v", targetURL, err)
	}
	obj, ok := decoded.(map[string]any)
	if !ok {
		return resp.StatusCode, nil, roomErr("invalid JSON response from %s: expected JSON object", targetURL)
	}
	return resp.StatusCode, obj, nil
}

func raiseForHTTPError(targetURL string, status int, doc map[string]any) error {
	msg := ""
	if e, ok := doc["error"]; ok && e != nil {
		msg = fmt.Sprint(e)
	}
	if msg == "" {
		if canon, err := CanonicalJSON(doc); err == nil {
			msg = canon
		}
	}
	code := fmt.Sprintf("http_%d", status)
	if c, ok := doc["code"].(string); ok && c != "" {
		code = c
	}
	hint, _ := doc["hint"].(string)
	return roomErrCoded(code, hint, "HTTP %d from %s: %s", status, targetURL, msg)
}

// NewPersistentHTTPClient returns an HTTP/1.1 keep-alive client tuned for low-latency room sync.
func NewPersistentHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   timeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
		DisableKeepAlives:   false,
		DisableCompression:  true,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

// SyncHTTP syncs a Willow room with a self-hosted pando willow serve relay.
// Uses persistent HTTP/1.1 GET /manifest + single-RTT POST /sync delta exchange
// so large blobs are never re-uploaded, falling back cleanly to legacy GET /events
// + POST /events on HTTP 404.
func SyncHTTP(localRoomDir, httpURL, token string, timeout time.Duration) (SyncResult, error) {
	client := NewPersistentHTTPClient(timeout)
	if tr, ok := client.Transport.(*http.Transport); ok {
		defer tr.CloseIdleConnections()
	}
	return SyncHTTPWithClient(client, localRoomDir, httpURL, token)
}

// SyncHTTPWithClient performs HTTP room sync reusing a caller-managed persistent http.Client.
func SyncHTTPWithClient(client *http.Client, localRoomDir, httpURL, token string) (SyncResult, error) {
	localAbs, err := filepath.Abs(localRoomDir)
	if err != nil {
		return SyncResult{}, roomErr("resolve local room dir: %v", err)
	}
	localPath := resolveExistingPrefix(localAbs)
	localRoom, err := LoadRoom(localPath)
	if err != nil {
		return SyncResult{}, err
	}
	rid := localRoom.RoomID
	base, err := validateHTTPURL(httpURL)
	if err != nil {
		return SyncResult{}, err
	}
	if client == nil {
		client = NewPersistentHTTPClient(15 * time.Second)
	}

	beforeEvents := mapKeysSet(localRoom.Delivered)
	beforeSummaries := mapKeysSet(localRoom.Summaries)
	beforeRejEv := mapKeysSet(localRoom.Rejected)
	beforeRejSum := mapKeysSet(localRoom.RejectedSummaries)

	status, manifest, err := httpRequestJSONStatus(client, base+"/manifest", http.MethodGet, nil, token)
	if err != nil {
		return SyncResult{}, err
	}
	if status == http.StatusOK {
		if remoteRID, ok := manifest["room_id"]; ok && remoteRID != nil {
			if rs, ok := remoteRID.(string); !ok || rs != rid {
				return SyncResult{}, roomErrCoded("room_mismatch", "", "remote room_id %v does not match local %q", remoteRID, rid)
			}
		}
		if remoteDigest, ok := manifest["digest"].(string); ok && remoteDigest == localRoom.Digest() {
			return SyncResult{
				RoomID:            rid,
				Transport:         "http",
				PulledEvents:      0,
				PushedEvents:      0,
				PulledSummaries:   0,
				PushedSummaries:   0,
				RejectedEvents:    0,
				RejectedSummaries: 0,
				QuarantinedEvents: len(localRoom.Quarantine),
				Digest:            localRoom.Digest(),
				Heads:             localRoom.Heads(),
			}, nil
		}

		rawEids, ok1 := manifest["event_ids"].([]any)
		rawSids, ok2 := manifest["summary_ids"].([]any)
		if manifest["event_ids"] == nil {
			rawEids, ok1 = []any{}, true
		}
		if manifest["summary_ids"] == nil {
			rawSids, ok2 = []any{}, true
		}
		if !ok1 || !ok2 {
			return SyncResult{}, roomErr("remote /manifest must contain list fields 'event_ids' and 'summary_ids'")
		}
		remoteEids := make(map[string]struct{}, len(rawEids))
		for _, x := range rawEids {
			remoteEids[fmt.Sprint(x)] = struct{}{}
		}
		remoteSids := make(map[string]struct{}, len(rawSids))
		for _, x := range rawSids {
			remoteSids[fmt.Sprint(x)] = struct{}{}
		}

		toPushEvents := make([]map[string]any, 0)
		for _, ev := range localRoom.OrderedEvents() {
			if _, exists := remoteEids[ev.EventID]; !exists {
				toPushEvents = append(toPushEvents, ev.ToMap())
			}
		}
		toPushSummaries := make([]map[string]any, 0)
		for _, sid := range sortedKeys(localRoom.Summaries) {
			if _, exists := remoteSids[sid]; !exists {
				toPushSummaries = append(toPushSummaries, localRoom.Summaries[sid].ToMap())
			}
		}

		syncReq := map[string]any{
			"have_events":    sortedKeys(localRoom.Delivered),
			"have_summaries": sortedKeys(localRoom.Summaries),
			"events":         toPushEvents,
			"summaries":      toPushSummaries,
		}
		syncStatus, syncResp, err := httpRequestJSONStatus(client, base+"/sync", http.MethodPost, syncReq, token)
		if err != nil {
			return SyncResult{}, err
		}
		if syncStatus != http.StatusOK {
			return SyncResult{}, raiseForHTTPError(base+"/sync", syncStatus, syncResp)
		}

		missingEv, okEv := syncResp["missing_events"].([]any)
		missingSum, okSum := syncResp["missing_summaries"].([]any)
		if syncResp["missing_events"] == nil {
			missingEv, okEv = []any{}, true
		}
		if syncResp["missing_summaries"] == nil {
			missingSum, okSum = []any{}, true
		}
		if !okEv || !okSum {
			return SyncResult{}, roomErr("remote /sync response must contain 'missing_events' and 'missing_summaries'")
		}

		for _, item := range missingEv {
			localRoom.IngestRawEvent(item, "")
		}
		pulledEvents := 0
		for _, eid := range sortedDiffKeys(localRoom.Delivered, beforeEvents) {
			if _, err := PersistEvent(localPath, localRoom.Delivered[eid]); err != nil {
				return SyncResult{}, err
			}
			pulledEvents++
		}

		for _, item := range missingSum {
			localRoom.IngestRawSummary(item, "")
		}
		pulledSummaries := 0
		for _, sid := range sortedDiffKeys(localRoom.Summaries, beforeSummaries) {
			if _, err := PersistSummary(localPath, localRoom.Summaries[sid]); err != nil {
				return SyncResult{}, err
			}
			pulledSummaries++
		}

		pushedEvents := len(toPushEvents)
		if v, exists := syncResp["accepted_events"]; exists && v != nil {
			if n, nerr := extractNonNegInt(v, "accepted_events"); nerr == nil {
				pushedEvents = int(n)
			}
		}
		pushedSummaries := len(toPushSummaries)
		if v, exists := syncResp["accepted_summaries"]; exists && v != nil {
			if n, nerr := extractNonNegInt(v, "accepted_summaries"); nerr == nil {
				pushedSummaries = int(n)
			}
		}

		return SyncResult{
			RoomID:            rid,
			Transport:         "http",
			PulledEvents:      pulledEvents,
			PushedEvents:      pushedEvents,
			PulledSummaries:   pulledSummaries,
			PushedSummaries:   pushedSummaries,
			RejectedEvents:    len(sortedDiffKeys(localRoom.Rejected, beforeRejEv)),
			RejectedSummaries: len(sortedDiffKeys(localRoom.RejectedSummaries, beforeRejSum)),
			QuarantinedEvents: len(localRoom.Quarantine),
			Digest:            localRoom.Digest(),
			Heads:             localRoom.Heads(),
		}, nil
	}

	if status != http.StatusNotFound {
		return SyncResult{}, raiseForHTTPError(base+"/manifest", status, manifest)
	}

	// Legacy fallback: GET /events + POST /events.
	evStatus, remoteDoc, err := httpRequestJSONStatus(client, base+"/events", http.MethodGet, nil, token)
	if err != nil {
		return SyncResult{}, err
	}
	if evStatus != http.StatusOK {
		return SyncResult{}, raiseForHTTPError(base+"/events", evStatus, remoteDoc)
	}
	if remoteRID, ok := remoteDoc["room_id"]; ok && remoteRID != nil {
		if rs, ok := remoteRID.(string); !ok || rs != rid {
			return SyncResult{}, roomErrCoded("room_mismatch", "", "remote room_id %v does not match local %q", remoteRID, rid)
		}
	}

	var remoteEventsRaw []any
	if rawEv, exists := remoteDoc["events"]; exists && rawEv != nil {
		list, ok := rawEv.([]any)
		if !ok {
			return SyncResult{}, roomErr("remote /events must contain list fields 'events' and 'summaries'")
		}
		remoteEventsRaw = list
	}
	var remoteSummariesRaw []any
	if rawSum, exists := remoteDoc["summaries"]; exists && rawSum != nil {
		list, ok := rawSum.([]any)
		if !ok {
			return SyncResult{}, roomErr("remote /events must contain list fields 'events' and 'summaries'")
		}
		remoteSummariesRaw = list
	}

	remoteEventIDs := make(map[string]struct{}, len(remoteEventsRaw))
	for _, item := range remoteEventsRaw {
		if m, ok := item.(map[string]any); ok {
			if eid, ok := m["event_id"].(string); ok {
				remoteEventIDs[eid] = struct{}{}
			}
		}
		localRoom.IngestRawEvent(item, "")
	}

	pulledEvents := 0
	for _, eid := range sortedDiffKeys(localRoom.Delivered, beforeEvents) {
		if _, err := PersistEvent(localPath, localRoom.Delivered[eid]); err != nil {
			return SyncResult{}, err
		}
		pulledEvents++
	}

	remoteSummaryIDs := make(map[string]struct{}, len(remoteSummariesRaw))
	for _, item := range remoteSummariesRaw {
		if m, ok := item.(map[string]any); ok {
			if sid, ok := m["summary_id"].(string); ok {
				remoteSummaryIDs[sid] = struct{}{}
			}
		}
		localRoom.IngestRawSummary(item, "")
	}

	pulledSummaries := 0
	for _, sid := range sortedDiffKeys(localRoom.Summaries, beforeSummaries) {
		if _, err := PersistSummary(localPath, localRoom.Summaries[sid]); err != nil {
			return SyncResult{}, err
		}
		pulledSummaries++
	}

	pushedEvents := 0
	for _, ev := range localRoom.OrderedEvents() {
		if _, exists := remoteEventIDs[ev.EventID]; exists {
			continue
		}
		pStatus, pDoc, err := httpRequestJSONStatus(client, base+"/events", http.MethodPost, ev.ToMap(), token)
		if err != nil {
			return SyncResult{}, err
		}
		if pStatus != http.StatusOK {
			return SyncResult{}, raiseForHTTPError(base+"/events", pStatus, pDoc)
		}
		pushedEvents++
	}

	pushedSummaries := 0
	for _, sid := range sortedKeys(localRoom.Summaries) {
		if _, exists := remoteSummaryIDs[sid]; exists {
			continue
		}
		pStatus, pDoc, err := httpRequestJSONStatus(client, base+"/events", http.MethodPost, localRoom.Summaries[sid].ToMap(), token)
		if err != nil {
			return SyncResult{}, err
		}
		if pStatus != http.StatusOK {
			return SyncResult{}, raiseForHTTPError(base+"/events", pStatus, pDoc)
		}
		pushedSummaries++
	}

	return SyncResult{
		RoomID:            rid,
		Transport:         "http",
		PulledEvents:      pulledEvents,
		PushedEvents:      pushedEvents,
		PulledSummaries:   pulledSummaries,
		PushedSummaries:   pushedSummaries,
		RejectedEvents:    len(sortedDiffKeys(localRoom.Rejected, beforeRejEv)),
		RejectedSummaries: len(sortedDiffKeys(localRoom.RejectedSummaries, beforeRejSum)),
		QuarantinedEvents: len(localRoom.Quarantine),
		Digest:            localRoom.Digest(),
		Heads:             localRoom.Heads(),
	}, nil
}

// SyncWithRemote dispatches room sync using a validated RemoteConfig.
func SyncWithRemote(localRoomDir string, remote RemoteConfig, timeout time.Duration) (SyncResult, error) {
	cfg, err := ValidateRemoteConfig(remote.Transport, remote.Target, remote.Branch, remote.AuthToken)
	if err != nil {
		return SyncResult{}, err
	}
	switch cfg.Transport {
	case "git":
		br := cfg.Branch
		if br == "" {
			br = "main"
		}
		return SyncGit(localRoomDir, cfg.Target, br, 4)
	case "ssh":
		return SyncSSH(localRoomDir, cfg.Target)
	case "dir":
		return SyncDir(localRoomDir, cfg.Target)
	default:
		return SyncHTTP(localRoomDir, cfg.Target, cfg.AuthToken, timeout)
	}
}

// JoinRoom initializes a room from a willow:// invite URI, saves its default
// remote into room.json, and syncs it immediately.
func JoinRoom(uri, root string, timeout time.Duration, getenv func(string) string, home string) (string, SyncResult, *WillowRoom, error) {
	parsed, err := ParseInviteURI(uri)
	if err != nil {
		return "", SyncResult{}, nil, err
	}
	rdir, err := InitRoom(parsed.RoomID, root, nil, getenv, home)
	if err != nil {
		return "", SyncResult{}, nil, err
	}
	remoteCfg, err := SaveRoomRemote(rdir, parsed.Transport, parsed.Target, parsed.Branch, parsed.AuthToken)
	if err != nil {
		return "", SyncResult{}, nil, err
	}
	res, err := SyncWithRemote(rdir, remoteCfg, timeout)
	if err != nil {
		return "", SyncResult{}, nil, err
	}
	rm, err := LoadRoom(rdir)
	if err != nil {
		return "", SyncResult{}, nil, err
	}
	return rdir, res, rm, nil
}

func ingestHTTPBatchAtomic(
	rm *WillowRoom,
	roomPath string,
	eventsIn []any,
	summariesIn []any,
) ([]string, []string, []string, []map[string]any, error) {
	rejectedDetails := make([]map[string]any, 0)
	parsedEvents := make([]RoomEvent, 0, len(eventsIn))
	parsedSummaries := make([]SummaryNode, 0, len(summariesIn))

	for _, item := range eventsIn {
		ev, err := ParseRoomEvent(item, rm.RoomID, "")
		if err != nil {
			code, hint := errorCodeAndHint(err)
			detail := map[string]any{"error": err.Error(), "code": code}
			if hint != "" {
				detail["hint"] = hint
			}
			rejectedDetails = append(rejectedDetails, detail)
			continue
		}
		if _, have := rm.Delivered[ev.EventID]; !have {
			parsedEvents = append(parsedEvents, ev)
		}
	}

	for _, item := range summariesIn {
		node, err := ParseSummaryNode(item, rm.RoomID, "")
		if err != nil {
			code, hint := errorCodeAndHint(err)
			detail := map[string]any{"error": err.Error(), "code": code}
			if hint != "" {
				detail["hint"] = hint
			}
			rejectedDetails = append(rejectedDetails, detail)
			continue
		}
		if _, have := rm.Summaries[node.SummaryID]; !have {
			parsedSummaries = append(parsedSummaries, node)
		}
	}

	// Validate causal/before(u) rules on a shallow scratch copy so rejected probes never mutate state.
	scratch := &WillowRoom{
		RoomID:            rm.RoomID,
		Delivered:         make(map[string]RoomEvent, len(rm.Delivered)+len(parsedEvents)),
		Quarantine:        make(map[string]RoomEvent, len(rm.Quarantine)+len(parsedEvents)),
		Rejected:          make(map[string]string, len(rm.Rejected)),
		Summaries:         make(map[string]SummaryNode),
		RejectedSummaries: make(map[string]string),
		Policy:            rm.Policy,
	}
	for k, v := range rm.Delivered {
		scratch.Delivered[k] = v
	}
	for k, v := range rm.Quarantine {
		scratch.Quarantine[k] = v
	}
	for k, v := range rm.Rejected {
		scratch.Rejected[k] = v
	}

	for _, ev := range parsedEvents {
		scratch.IngestEvent(ev)
	}

	for _, ev := range parsedEvents {
		if reason, bad := scratch.Rejected[ev.EventID]; bad {
			if _, wasBad := rm.Rejected[ev.EventID]; !wasBad {
				rejectedDetails = append(rejectedDetails, map[string]any{
					"event_id": ev.EventID,
					"error":    reason,
					"code":     "invalid_before_u",
					"hint":     "Ensure reply_to or lease prompt_id appears in causal ancestor parents (before(u)).",
				})
			}
		}
	}

	newEventIDs := make([]string, 0)
	for eid := range scratch.Delivered {
		if _, had := rm.Delivered[eid]; !had {
			newEventIDs = append(newEventIDs, eid)
		}
	}
	sort.Strings(newEventIDs)

	newQuarantinedIDs := make([]string, 0)
	for qid := range scratch.Quarantine {
		if _, had := rm.Quarantine[qid]; !had {
			newQuarantinedIDs = append(newQuarantinedIDs, qid)
		}
	}
	sort.Strings(newQuarantinedIDs)

	seenNewSummaries := make(map[string]SummaryNode, len(parsedSummaries))
	newSummaryIDs := make([]string, 0)
	for _, node := range parsedSummaries {
		if _, had := rm.Summaries[node.SummaryID]; !had {
			if _, seen := seenNewSummaries[node.SummaryID]; !seen {
				seenNewSummaries[node.SummaryID] = node
				newSummaryIDs = append(newSummaryIDs, node.SummaryID)
			}
		}
	}
	sort.Strings(newSummaryIDs)

	// Persist valid objects to disk first, then commit atomically to RAM.
	for _, eid := range newEventIDs {
		if _, err := PersistEvent(roomPath, scratch.Delivered[eid]); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	for _, sid := range newSummaryIDs {
		if _, err := PersistSummary(roomPath, seenNewSummaries[sid]); err != nil {
			return nil, nil, nil, nil, err
		}
	}

	for _, eid := range newEventIDs {
		rm.Delivered[eid] = scratch.Delivered[eid]
		delete(rm.Quarantine, eid)
	}
	for _, qid := range newQuarantinedIDs {
		rm.Quarantine[qid] = scratch.Quarantine[qid]
	}
	for _, sid := range newSummaryIDs {
		rm.Summaries[sid] = seenNewSummaries[sid]
	}

	return newEventIDs, newSummaryIDs, newQuarantinedIDs, rejectedDetails, nil
}

type roomHTTPHandler struct {
	roomPath string
	roomID   string
	token    string
	mu       sync.RWMutex
	rm       *WillowRoom
}

// NewHTTPHandler constructs an http.Handler serving a single Willow room relay
// kept resident in RAM behind a sync.RWMutex.
func NewHTTPHandler(roomDir, token string) (http.Handler, string, error) {
	abs, err := filepath.Abs(roomDir)
	if err != nil {
		return nil, "", roomErr("resolve room path: %v", err)
	}
	resolved := resolveExistingPrefix(abs)
	rm, err := LoadRoom(resolved)
	if err != nil {
		return nil, "", err
	}
	h := &roomHTTPHandler{
		roomPath: resolved,
		roomID:   rm.RoomID,
		token:    token,
		rm:       rm,
	}
	return h, rm.RoomID, nil
}

func (h *roomHTTPHandler) authorized(r *http.Request) bool {
	if h.token == "" {
		return true
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	provided := auth[len(prefix):]
	return subtle.ConstantTimeCompare([]byte(provided), []byte(h.token)) == 1
}

func writeJSONResponse(w http.ResponseWriter, status int, body any) {
	canon, err := CanonicalJSON(body)
	if err != nil {
		canon = `{"code":"internal_error","error":"internal encode error","ok":false}`
		status = http.StatusInternalServerError
	}
	raw := []byte(canon + "\n")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeErrorJSON(w http.ResponseWriter, status int, errMsg, code, hint string, rejected []map[string]any) {
	if code == "" {
		code = "bad_request"
	}
	body := map[string]any{
		"ok":    false,
		"error": errMsg,
		"code":  code,
	}
	if hint != "" {
		body["hint"] = hint
	}
	if rejected != nil {
		body["rejected"] = rejected
	}
	writeJSONResponse(w, status, body)
}

func writeTextResponse(w http.ResponseWriter, status int, text, contentType string) {
	raw := []byte(text)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (h *roomHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.handleGet(w, r)
	case http.MethodPost:
		h.handlePost(w, r)
	default:
		writeErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed", "", nil)
	}
}

func sortedSummaryList(rm *WillowRoom) []SummaryNode {
	allSummaries := make([]SummaryNode, 0, len(rm.Summaries))
	for _, n := range rm.Summaries {
		allSummaries = append(allSummaries, n)
	}
	sort.Slice(allSummaries, func(i, j int) bool {
		if allSummaries[i].Level != allSummaries[j].Level {
			return allSummaries[i].Level < allSummaries[j].Level
		}
		if allSummaries[i].HLCMS != allSummaries[j].HLCMS {
			return allSummaries[i].HLCMS < allSummaries[j].HLCMS
		}
		return allSummaries[i].SummaryID < allSummaries[j].SummaryID
	})
	return allSummaries
}

func (h *roomHTTPHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/health" {
		writeJSONResponse(w, http.StatusOK, map[string]any{"ok": true, "room_id": h.roomID})
		return
	}
	if !h.authorized(r) {
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "unauthorized", "", nil)
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	rm := h.rm

	switch {
	case path == "/manifest":
		writeJSONResponse(w, http.StatusOK, rm.Manifest())
	case path == "/status":
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"room_id":     rm.RoomID,
			"digest":      rm.Digest(),
			"events":      len(rm.Delivered),
			"summaries":   len(rm.Summaries),
			"heads":       rm.Heads(),
			"quarantined": len(rm.Quarantine),
			"rejected":    len(rm.Rejected) + len(rm.RejectedSummaries),
		})
	case path == "/view":
		qs := r.URL.Query()
		maxBytes := DefaultMaxViewBytes
		if rawMax := qs.Get("max_bytes"); rawMax != "" {
			parsed, perr := strconv.Atoi(rawMax)
			if perr != nil {
				writeErrorJSON(w, http.StatusBadRequest, "invalid max_bytes", "invalid_max_bytes", "", nil)
				return
			}
			maxBytes = parsed
		}
		fmtParam := qs.Get("format")
		if fmtParam == "" {
			fmtParam = "json"
		}
		switch fmtParam {
		case "md":
			md, verr := rm.RenderMarkdown(maxBytes)
			if verr != nil {
				code, hint := errorCodeAndHint(verr)
				writeErrorJSON(w, http.StatusBadRequest, verr.Error(), code, hint, nil)
				return
			}
			writeTextResponse(w, http.StatusOK, md, "text/markdown; charset=utf-8")
		case "json":
			view, verr := rm.RenderView(maxBytes)
			if verr != nil {
				code, hint := errorCodeAndHint(verr)
				writeErrorJSON(w, http.StatusBadRequest, verr.Error(), code, hint, nil)
				return
			}
			writeJSONResponse(w, http.StatusOK, view)
		default:
			writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("unsupported format %q", fmtParam), "invalid_format", "", nil)
		}
	case path == "/events":
		ordered := rm.OrderedEvents()
		evList := make([]map[string]any, 0, len(ordered))
		for _, ev := range ordered {
			evList = append(evList, ev.ToMap())
		}
		allSummaries := sortedSummaryList(rm)
		sumList := make([]map[string]any, 0, len(allSummaries))
		for _, n := range allSummaries {
			sumList = append(sumList, n.ToMap())
		}
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"room_id":   rm.RoomID,
			"events":    evList,
			"summaries": sumList,
		})
	case strings.HasPrefix(path, "/events/"):
		eventKey := strings.TrimPrefix(path, "/events/")
		ev, err := rm.GetEvent(eventKey)
		if err != nil {
			code, _ := errorCodeAndHint(err)
			status := http.StatusNotFound
			if code == "ambiguous_event_id" {
				status = http.StatusConflict
			}
			writeErrorJSON(w, status, err.Error(), code, "", nil)
			return
		}
		writeJSONResponse(w, http.StatusOK, ev.ToMap())
	default:
		writeErrorJSON(w, http.StatusNotFound, "not found", "not_found", "", nil)
	}
}

func (h *roomHTTPHandler) readJSONObject(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	if r.ContentLength > MaxHTTPBodyBytes {
		writeErrorJSON(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("payload exceeds %d byte limit", MaxHTTPBodyBytes), "payload_too_large", "", nil)
		return nil, false
	}
	rawBytes, err := io.ReadAll(io.LimitReader(r.Body, MaxHTTPBodyBytes+1))
	if err != nil {
		writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("read body: %v", err), "invalid_json", "Send valid UTF-8 JSON.", nil)
		return nil, false
	}
	if len(rawBytes) > MaxHTTPBodyBytes {
		writeErrorJSON(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("payload exceeds %d byte limit", MaxHTTPBodyBytes), "payload_too_large", "", nil)
		return nil, false
	}
	decoded, err := decodeJSONUseNumber(rawBytes)
	if err != nil {
		writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err), "invalid_json", "Send valid UTF-8 JSON.", nil)
		return nil, false
	}
	body, ok := decoded.(map[string]any)
	if !ok || body == nil {
		writeErrorJSON(w, http.StatusBadRequest, "body must be a JSON object", "invalid_json", "Wrap payload in a JSON object.", nil)
		return nil, false
	}
	return body, true
}

func (h *roomHTTPHandler) handlePost(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeErrorJSON(w, http.StatusUnauthorized, "unauthorized", "unauthorized", "", nil)
		return
	}
	if r.URL.Path != "/events" && r.URL.Path != "/sync" {
		writeErrorJSON(w, http.StatusNotFound, "not found", "not_found", "", nil)
		return
	}
	body, ok := h.readJSONObject(w, r)
	if !ok {
		return
	}
	if r.URL.Path == "/sync" {
		h.handlePostSync(w, body)
		return
	}
	h.handlePostEvents(w, body)
}

func extractOptionalListField(body map[string]any, key string) ([]any, bool) {
	raw, exists := body[key]
	if !exists || raw == nil {
		return []any{}, true
	}
	list, ok := raw.([]any)
	return list, ok
}

func (h *roomHTTPHandler) handlePostSync(w http.ResponseWriter, body map[string]any) {
	haveEventsRaw, ok1 := extractOptionalListField(body, "have_events")
	haveSummariesRaw, ok2 := extractOptionalListField(body, "have_summaries")
	eventsIn, ok3 := extractOptionalListField(body, "events")
	summariesIn, ok4 := extractOptionalListField(body, "summaries")
	if !ok1 || !ok2 || !ok3 || !ok4 {
		writeErrorJSON(
			w,
			http.StatusBadRequest,
			"sync fields must be JSON lists",
			"invalid_sync_request",
			"Provide JSON lists for have_events, have_summaries, events, and summaries.",
			nil,
		)
		return
	}

	haveEvents := make(map[string]struct{}, len(haveEventsRaw))
	for _, x := range haveEventsRaw {
		s, ok := x.(string)
		if !ok {
			writeErrorJSON(w, http.StatusBadRequest, "have_events and have_summaries must contain only string IDs", "invalid_sync_request", "", nil)
			return
		}
		haveEvents[s] = struct{}{}
	}
	haveSummaries := make(map[string]struct{}, len(haveSummariesRaw))
	for _, x := range haveSummariesRaw {
		s, ok := x.(string)
		if !ok {
			writeErrorJSON(w, http.StatusBadRequest, "have_events and have_summaries must contain only string IDs", "invalid_sync_request", "", nil)
			return
		}
		haveSummaries[s] = struct{}{}
	}

	h.mu.Lock()
	rm := h.rm
	newEvents, newSummaries, newQuarantined, rejectedDetails, err := ingestHTTPBatchAtomic(rm, h.roomPath, eventsIn, summariesIn)
	if err != nil {
		h.mu.Unlock()
		writeErrorJSON(w, http.StatusInternalServerError, err.Error(), "internal_error", "", nil)
		return
	}
	if len(rejectedDetails) > 0 && len(newEvents) == 0 && len(newSummaries) == 0 && len(newQuarantined) == 0 {
		h.mu.Unlock()
		first := rejectedDetails[0]
		errMsg, _ := first["error"].(string)
		code, _ := first["code"].(string)
		if code == "" {
			code = "rejected"
		}
		hint, _ := first["hint"].(string)
		writeErrorJSON(w, http.StatusBadRequest, errMsg, code, hint, rejectedDetails)
		return
	}

	clientKnownEv := make(map[string]struct{}, len(haveEvents)+len(newEvents))
	for k := range haveEvents {
		clientKnownEv[k] = struct{}{}
	}
	for _, eid := range newEvents {
		clientKnownEv[eid] = struct{}{}
	}
	clientKnownSum := make(map[string]struct{}, len(haveSummaries)+len(newSummaries))
	for k := range haveSummaries {
		clientKnownSum[k] = struct{}{}
	}
	for _, sid := range newSummaries {
		clientKnownSum[sid] = struct{}{}
	}

	missingEvents := make([]map[string]any, 0)
	for _, ev := range rm.OrderedEvents() {
		if _, known := clientKnownEv[ev.EventID]; !known {
			missingEvents = append(missingEvents, ev.ToMap())
		}
	}
	missingSummaries := make([]map[string]any, 0)
	for _, node := range sortedSummaryList(rm) {
		if _, known := clientKnownSum[node.SummaryID]; !known {
			missingSummaries = append(missingSummaries, node.ToMap())
		}
	}
	resp := map[string]any{
		"ok":                 true,
		"room_id":            rm.RoomID,
		"accepted_events":    len(newEvents),
		"accepted_summaries": len(newSummaries),
		"rejected":           rejectedDetails,
		"missing_events":     missingEvents,
		"missing_summaries":  missingSummaries,
		"digest":             rm.Digest(),
		"heads":              rm.Heads(),
	}
	h.mu.Unlock()

	writeJSONResponse(w, http.StatusOK, resp)
}

func (h *roomHTTPHandler) handlePostEvents(w http.ResponseWriter, body map[string]any) {
	var eventsIn []any
	var summariesIn []any
	_, hasEvents := body["events"]
	_, hasSummaries := body["summaries"]
	if hasEvents || hasSummaries {
		if hasEvents {
			list, ok := body["events"].([]any)
			if !ok {
				writeErrorJSON(w, http.StatusBadRequest, "'events' must be a list", "invalid_payload", "", nil)
				return
			}
			eventsIn = append(eventsIn, list...)
		}
		if hasSummaries {
			list, ok := body["summaries"].([]any)
			if !ok {
				writeErrorJSON(w, http.StatusBadRequest, "'summaries' must be a list", "invalid_payload", "", nil)
				return
			}
			summariesIn = append(summariesIn, list...)
		}
	} else if _, hasSumID := body["summary_id"]; hasSumID {
		summariesIn = append(summariesIn, body)
	} else if _, hasEvID := body["event_id"]; hasEvID {
		eventsIn = append(eventsIn, body)
	} else {
		writeErrorJSON(
			w,
			http.StatusBadRequest,
			"expected event_id, summary_id, or events/summaries batch",
			"invalid_payload",
			"POST a signed RoomEvent JSON object, a SummaryNode, or {'events': [...], 'summaries': [...]}.",
			nil,
		)
		return
	}

	h.mu.Lock()
	rm := h.rm
	newEvents, newSummaries, newQuarantined, rejectedDetails, err := ingestHTTPBatchAtomic(rm, h.roomPath, eventsIn, summariesIn)
	if err != nil {
		h.mu.Unlock()
		writeErrorJSON(w, http.StatusInternalServerError, err.Error(), "internal_error", "", nil)
		return
	}
	if len(rejectedDetails) > 0 && len(newEvents) == 0 && len(newSummaries) == 0 && len(newQuarantined) == 0 {
		h.mu.Unlock()
		first := rejectedDetails[0]
		errMsg, _ := first["error"].(string)
		code, _ := first["code"].(string)
		if code == "" {
			code = "rejected"
		}
		hint, _ := first["hint"].(string)
		writeErrorJSON(w, http.StatusBadRequest, errMsg, code, hint, rejectedDetails)
		return
	}

	digest := rm.Digest()
	heads := rm.Heads()
	h.mu.Unlock()

	writeJSONResponse(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"accepted_events":    len(newEvents),
		"accepted_summaries": len(newSummaries),
		"rejected":           rejectedDetails,
		"digest":             digest,
		"heads":              heads,
	})
}

// ServeHTTP runs the zero-dependency HTTP JSON relay for one Willow room until
// ctx is canceled. If onListen is non-nil, it is called with the bound host:port
// address before serving requests.
func ServeHTTP(ctx context.Context, roomDir, bind, token string, onListen func(roomID, addr string)) error {
	if bind == "" {
		bind = DefaultHTTPBind
	}
	host, port, err := ParseBindAddress(bind)
	if err != nil {
		return err
	}
	handler, roomID, err := NewHTTPHandler(roomDir, token)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return roomErr("listen %s: %v", bind, err)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if onListen != nil {
		onListen(roomID, ln.Addr().String())
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-errCh
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
