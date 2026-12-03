package chief

import (
	"context"
	"embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// runtime is what pi-durable is installed from: the packages, and a lock file with the version and
// checksum of every one of them and of everything they depend on.
//
//go:embed runtime/package.json runtime/deno.lock
var runtime embed.FS

// Install puts pi-durable in dir with Deno, exactly as the lock file this server was built with has it:
// a package whose contents differ from its checksum is refused, and no package's install script is run.
// Messages go to out.
func Install(ctx context.Context, deno, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{"package.json", "deno.lock"} {
		b, err := runtime.ReadFile("runtime/" + name)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return err
		}
	}
	// What Deno downloads is linked into dir's node_modules; the downloads themselves are not kept.
	cache := filepath.Join(dir, ".download")
	defer os.RemoveAll(cache)
	cmd := exec.CommandContext(ctx, deno, "install", "--frozen", "--quiet")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "DENO_DIR=" + cache, "DENO_NO_UPDATE_CHECK=1", "NO_COLOR=1"}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("deno install: %w", err)
	}
	if !Installed(dir) {
		return fmt.Errorf("deno install left no pi-durable in %s", dir)
	}
	return nil
}

// Installed reports whether dir has pi-durable in it.
func Installed(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "node_modules", "@earendil-works", "pi-durable"))
	return err == nil
}
