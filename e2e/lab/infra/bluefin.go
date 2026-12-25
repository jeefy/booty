package infra

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/versions"
)

// seedTimeout bounds the one-time download of a Bluefin release.
const seedTimeout = 60 * time.Minute

// seedPoll is how often the seed's manifest is checked.
var seedPoll = 5 * time.Second

// BluefinCacheDir holds one directory per cached Bluefin release, laid out
// as Booty's DataDir/bluefin/<version>. It is under State.CacheDir(), so
// it survives `lab down`.
func BluefinCacheDir(st labenv.State) string {
	return filepath.Join(st.CacheDir(), config.BluefinDir)
}

// checkRelease confirms dir holds a complete release of version: a valid
// manifest.json (versions.LoadBluefinManifest) for that version and every
// file it names, non-empty.
func checkRelease(dir, version string) error {
	m, err := versions.LoadBluefinManifest(dir)
	if err != nil {
		return err
	}
	if m.Version != version {
		return fmt.Errorf("%s holds Bluefin %s, want %s", dir, m.Version, version)
	}
	for _, f := range m.Files() {
		fi, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() || fi.Size() == 0 {
			return fmt.Errorf("%s: not a non-empty regular file", filepath.Join(dir, f))
		}
	}
	return nil
}

// seedArgs are the flags of the seed Booty: the lab Booty's ports and
// server IP, no ProxyDHCP, no Flatcar or CoreOS, and the pinned Bluefin
// release, which its startup version check downloads into dataDir.
func seedArgs(dataDir, version string) []string {
	return []string{
		bootyFlag(config.DataDir, dataDir),
		bootyFlag(config.ServerIP, labenv.HostIP),
		bootyFlag(config.HttpPort, labenv.LabBootyHTTPPort),
		bootyFlag(config.TFTPPort, labenv.LabBootyTFTPPort),
		bootyFlag(config.BluefinVersion, version),
		bootyFlag(config.FlatcarChannel, config.ChannelNone),
		bootyFlag(config.CoreOSChannel, config.ChannelNone),
		bootyFlag(config.Platform, config.PlatformOff),
		bootyFlag(config.Auth, auth.ModeNone),
	}
}

// EnsureBluefin makes BLUEFIN_VERSION the release the lab Booty serves. A
// release missing from the cache is downloaded once by bootyBin itself
// (seedBluefin). The cached release is then copied, reflinked where the
// filesystem can, to <state>/booty-data/bluefin/<version>, and the current
// and lastGood links point at it, so the lab Booty's startup check finds
// the pin already installed and downloads nothing.
func EnsureBluefin(ctx context.Context, env labenv.Env, v labenv.Versions, bootyBin string) error {
	version := v.Get("BLUEFIN_VERSION")
	cached := filepath.Join(BluefinCacheDir(env.State), version)
	if err := checkRelease(cached, version); err != nil {
		if err := seedBluefin(ctx, env, version, bootyBin); err != nil {
			return fmt.Errorf("download Bluefin %s: %w", version, err)
		}
		if err := checkRelease(cached, version); err != nil {
			return fmt.Errorf("downloaded Bluefin %s: %w", version, err)
		}
	}
	return installRelease(ctx, env, cached, version)
}

// installRelease copies the cached release into the lab Booty's data dir
// unless an identical release is already there, then links it.
func installRelease(ctx context.Context, env labenv.Env, cached, version string) error {
	dir := filepath.Join(env.State.BootyDataDir(), config.BluefinDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(dir, version)
	if checkRelease(dst, version) != nil {
		tmp := dst + ".copy"
		for _, p := range []string{dst, tmp} {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
		cp := env.Command(ctx, "cp", "-R", "--reflink=auto", "--preserve=mode,timestamps", cached, tmp)
		if _, err := labenv.Output(cp); err != nil {
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			return err
		}
	}
	for _, link := range []string{versions.CurrentLink, versions.LastGoodLink} {
		if err := config.ReplaceSymlink(version, filepath.Join(dir, link)); err != nil {
			return err
		}
	}
	return nil
}

// seedBluefin downloads version into the cache by running bootyBin with
// seedArgs against <cache>/.seed until its bluefin/current/manifest.json
// names version, then moves the release into the cache. The seed listens
// on the lab Booty's ports, so the lab Booty is stopped first and the lab
// nft table, which keeps those ports off every other interface, must be
// loaded. A failed seed leaves <cache>/.seed for the next attempt, whose
// Booty keeps the files that already verify.
func seedBluefin(ctx context.Context, env labenv.Env, version, bootyBin string) error {
	if err := StopLabBooty(ctx, env); err != nil {
		return err
	}
	if err := CheckNFT(ctx, env); err != nil {
		return err
	}
	cache := BluefinCacheDir(env.State)
	seed := filepath.Join(cache, ".seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		return err
	}
	logPath := filepath.Join(cache, ".seed.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()

	seedCtx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := env.Command(seedCtx, bootyBin, seedArgs(seed, version)...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	err = waitSeed(ctx, filepath.Join(seed, config.BluefinDir, versions.CurrentLink), version, done)
	stop()
	<-done
	if err != nil {
		return fmt.Errorf("%w (seed Booty: %v, log: %s)", err, waitErr, logPath)
	}

	dst := filepath.Join(cache, version)
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(seed, config.BluefinDir, version), dst); err != nil {
		return err
	}
	return errors.Join(os.RemoveAll(seed), os.Remove(logPath))
}

// waitSeed polls the seed's current manifest until it names version. It
// fails when done closes first because the seed exited, when seedTimeout
// passes, or when ctx ends.
func waitSeed(ctx context.Context, current, version string, done <-chan struct{}) error {
	deadline := time.NewTimer(seedTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(seedPoll)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return fmt.Errorf("seed Booty exited before Bluefin %s was installed", version)
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("bluefin %s not installed after %s", version, seedTimeout)
		case <-tick.C:
			if m, err := versions.LoadBluefinManifest(current); err == nil && m.Version == version {
				return nil
			}
		}
	}
}
