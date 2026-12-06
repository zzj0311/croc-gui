// Command package builds the desktop companion and bundles the pinned croc CLI.
package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"crocgui/internal/crocoverlay"
	"crocgui/internal/releaseinfo"
)

const crocModule = "github.com/schollz/croc/v11"
const crocRelease = "v11.6.8"

func main() {
	target := flag.String("target", runtime.GOOS+"/"+runtime.GOARCH, "target OS and architecture")
	output := flag.String("out", "dist", "package and staging directory")
	version := flag.String("version", releaseinfo.Version, "release version")
	flag.Parse()
	if err := pack(*target, *output, *version); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func pack(target, output, version string) error {
	if !regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`).MatchString(version) {
		return errors.New("choose a stable version in v1.2.3 form")
	}
	goos, arch, ok := strings.Cut(target, "/")
	if !ok || (goos != "windows" && goos != "linux" && goos != "darwin") ||
		(arch != "amd64" && arch != "arm64") {
		return errors.New("choose windows, linux, or darwin with architecture amd64 or arm64")
	}
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(root, "web", "index.html")); err != nil {
		return errors.New("run the packaging command from the project root")
	}
	out, err := filepath.Abs(output)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(out, ".package-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	label := "CrocGUI-" + goos + "-" + arch
	packageDir := filepath.Join(temp, label)
	binDir := packageDir
	appBundle := filepath.Join(packageDir, "Croc GUI.app")
	if goos == "darwin" {
		binDir = filepath.Join(appBundle, "Contents", "MacOS")
	}
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return err
	}
	suffix := ""
	if goos == "windows" {
		suffix = ".exe"
	}
	env := buildEnvironment(goos, arch)
	source, err := crocSource(root, env)
	if err != nil {
		return err
	}
	patched := filepath.Join(temp, "croc-source")
	if err := copyTree(source, patched); err != nil {
		return err
	}
	overlay, err := crocoverlay.Write(patched, filepath.Join(temp, "overlay"))
	if err != nil {
		return err
	}
	modfile := filepath.Join(temp, "crocgui.mod")
	for _, ext := range []string{"mod", "sum"} {
		if err := copyFile(filepath.Join(root, "go."+ext), filepath.Join(temp, "crocgui."+ext)); err != nil {
			return err
		}
	}
	if err := run(root, env, goBinary(), "mod", "edit", "-modfile", modfile, "-replace="+crocModule+"="+patched); err != nil {
		return err
	}
	app := filepath.Join(binDir, "crocgui"+suffix)
	args := []string{"build", "-mod=mod", "-modfile", modfile, "-trimpath", "-overlay", overlay,
		"-tags", "desktop,production,purego,crocworker,croc_no_tailcat", "-o", app}
	linkerFlags := "-X=crocgui/internal/releaseinfo.Version=" + version
	if goos == "windows" {
		linkerFlags += " -H=windowsgui"
	}
	args = append(args, "-ldflags", linkerFlags)
	if err := run(root, env, goBinary(), append(args, ".")...); err != nil {
		return err
	}
	// Keep the CLI's dependency graph independent of the desktop app.
	module := filepath.Join(temp, "croc-build")
	if err := os.Mkdir(module, 0755); err != nil {
		return err
	}
	mod := "module crocgui-packaging\n\ngo 1.27.4\n\nrequire " + crocModule + " " + crocRelease + "\n"
	if err := os.WriteFile(filepath.Join(module, "go.mod"), []byte(mod), 0644); err != nil {
		return err
	}
	if err := run(module, env, goBinary(), "mod", "edit", "-replace="+crocModule+"="+patched); err != nil {
		return err
	}
	croc := filepath.Join(binDir, "croc"+suffix)
	if err := run(module, env, goBinary(), "build", "-mod=mod", "-trimpath", "-overlay", overlay,
		"-tags", "croc_no_tailcat", "-o", croc, crocModule); err != nil {
		return err
	}
	if err := copyFile(filepath.Join(source, "LICENSE"), filepath.Join(packageDir, "croc-LICENSE.txt")); err != nil {
		return err
	}
	if err := copyFile(filepath.Join(root, "README.md"), filepath.Join(packageDir, "README.md")); err != nil {
		return err
	}
	if goos == "darwin" {
		if err := os.WriteFile(filepath.Join(appBundle, "Contents", "Info.plist"), []byte(infoPlist), 0644); err != nil {
			return err
		}
		if runtime.GOOS == "darwin" {
			for _, target := range []string{croc, appBundle} {
				if err := run(root, os.Environ(), "codesign", "--force", "--sign", "-", target); err != nil {
					return err
				}
			}
		}
	}
	filename := filepath.Join(out, label+".zip")
	if err := zipDir(temp, packageDir, filename); err != nil {
		return err
	}
	fmt.Println(filename)
	return nil
}

func goBinary() string {
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(runtime.GOROOT(), "bin", name)
}

func buildEnvironment(goos, arch string) []string {
	var clean []string
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		switch strings.ToUpper(key) {
		case "GOOS", "GOARCH", "CGO_ENABLED", "GOWORK", "GOFLAGS":
		default:
			clean = append(clean, item)
		}
	}
	return append(clean, "GOOS="+goos, "GOARCH="+arch, "CGO_ENABLED=0", "GOWORK=off")
}

func run(dir string, env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func crocSource(dir string, env []string) (string, error) {
	cmd := exec.Command(goBinary(), "mod", "download", "-json", crocModule+"@"+crocRelease)
	cmd.Dir, cmd.Env, cmd.Stderr = dir, env, os.Stderr
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	var result struct{ Dir string }
	if err := json.Unmarshal(output, &result); err != nil {
		return "", err
	}
	if result.Dir == "" {
		return "", errors.New("could not locate croc source and license")
	}
	return result.Dir, nil
}

func copyFile(source, dest string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0644)
}

func copyTree(source, dest string) error {
	return filepath.WalkDir(source, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, name)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		return copyFile(name, target)
	})
}

func zipDir(base, dir, filename string) error {
	file, err := os.CreateTemp(filepath.Dir(filename), ".archive-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writer := zip.NewWriter(file)
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		pathInZip, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(pathInZip)
		header.Method = zip.Deflate
		if strings.HasPrefix(filepath.Base(path), "croc") && !strings.Contains(filepath.Base(path), "LICENSE") {
			// Preserve executable mode even when cross-packaging on Windows.
			header.SetMode(0755)
		}
		out, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(out, in)
		return err
	})
	closeZip, closeFile := writer.Close(), file.Close()
	if err := errors.Join(err, closeZip, closeFile); err != nil {
		return err
	}
	return os.Rename(file.Name(), filename)
}

const infoPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "https://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleExecutable</key><string>crocgui</string>
  <key>CFBundleIdentifier</key><string>local.crocgui.app</string>
  <key>CFBundleName</key><string>Croc GUI</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleVersion</key><string>1</string>
  <key>LSUIElement</key><true/>
  <key>NSLocalNetworkUsageDescription</key><string>Croc GUI discovers paired devices and transfers files on your local network.</string>
  <key>NSBonjourServices</key><array><string>_crocgui._tcp</string></array>
</dict></plist>
`
