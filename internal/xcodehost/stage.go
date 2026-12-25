package xcodehost

import (
	"crypto/sha256"
	"debug/macho"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const (
	loadCommandBuildVersion     = 0x32
	loadCommandVersionMinIphone = 0x25
	platformIOS                 = 2
	platformMacCatalyst         = 6
)

// stageApp rewrites a built iOS `.app` as a Mac Catalyst bundle at `dest` and returns its executable and
// the app's original bundle identifier. The source bundle is not modified.
func stageApp(appPath, dest string) (executable, bundleID string, err error) {
	info, err := readPlist(filepath.Join(appPath, "Info.plist"))
	if err != nil {
		return "", "", err
	}
	name, _ := info["CFBundleExecutable"].(string)
	bundleID, _ = info["CFBundleIdentifier"].(string)
	if name == "" || bundleID == "" {
		return "", "", fmt.Errorf("%s has no CFBundleExecutable or CFBundleIdentifier", appPath)
	}

	contents := filepath.Join(dest, "Contents")
	macOS, resources, frameworks := filepath.Join(contents, "MacOS"), filepath.Join(contents, "Resources"), filepath.Join(contents, "Frameworks")
	for _, d := range []string{macOS, resources} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", "", err
		}
	}
	entries, err := os.ReadDir(appPath)
	if err != nil {
		return "", "", err
	}
	for _, e := range entries {
		target := filepath.Join(resources, e.Name())
		switch {
		case e.Name() == name || strings.HasSuffix(e.Name(), ".dylib"):
			target = filepath.Join(macOS, e.Name())
		case e.Name() == "Frameworks":
			target = frameworks
		}
		switch e.Name() {
		case "Info.plist", "PkgInfo", "_CodeSignature", "embedded.mobileprovision", "__preview.dylib", "PlugIns", "Extensions", "Watch":
			continue
		}
		// `-c` clones on APFS, so large asset catalogs cost nothing.
		if out, err := exec.Command("cp", "-cR", filepath.Join(appPath, e.Name()), target).CombinedOutput(); err != nil {
			return "", "", fmt.Errorf("copy %s: %w\n%s", e.Name(), err, out)
		}
	}
	if _, err := os.Stat(frameworks); err == nil {
		// iOS executables look for frameworks next to themselves.
		if err := os.Symlink("../Frameworks", filepath.Join(macOS, "Frameworks")); err != nil {
			return "", "", err
		}
	}

	sum := sha256.Sum256([]byte(bundleID))
	info["CFBundleIdentifier"] = "local.stebe.host." + hex.EncodeToString(sum[:])[:10]
	info["LSUIElement"] = true
	info["UIDeviceFamily"] = []int{1, 2}
	for _, k := range []string{"LSRequiresIPhoneOS", "MinimumOSVersion", "CFBundleSupportedPlatforms", "DTPlatformName", "UIRequiredDeviceCapabilities"} {
		delete(info, k)
	}
	if err := writePlist(filepath.Join(contents, "Info.plist"), info); err != nil {
		return "", "", err
	}
	if err := retagBinaries(macOS, frameworks); err != nil {
		return "", "", err
	}
	return filepath.Join(macOS, name), bundleID, nil
}

// retagBinaries converts and signs every Mach-O file. The folder of the main executable must be the first one.
func retagBinaries(dirs ...string) error {
	byDepth := map[int][]string{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			changed, err := retagMachO(path)
			if err != nil {
				return fmt.Errorf("%s: %w", filepath.Base(path), err)
			}
			if changed {
				depth := strings.Count(path, string(filepath.Separator))
				if dir == dirs[0] {
					depth = 0 // Signing the main executable seals the whole bundle, so its folder comes last.
				}
				byDepth[depth] = append(byDepth[depth], path)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	// A signature covers nested code, so nested code must be signed first.
	depths := slices.Sorted(maps.Keys(byDepth))
	slices.Reverse(depths)
	for _, depth := range depths {
		if err := signAll(byDepth[depth]); err != nil {
			return err
		}
	}
	return nil
}

func signAll(binaries []string) error {
	var wg sync.WaitGroup
	failures := make([]error, len(binaries))
	for i, b := range binaries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := exec.Command("codesign", "-s", "-", "--force", b).CombinedOutput(); err != nil {
				failures[i] = fmt.Errorf("sign %s: %w\n%s", filepath.Base(b), err, out)
			}
		}()
	}
	wg.Wait()
	return errors.Join(failures...)
}

// retagMachO changes the platform of every slice from iOS to Mac Catalyst in place.
// It reports false for files that are not Mach-O.
func retagMachO(path string) (bool, error) {
	isMachO, err := hasMachOMagic(path)
	if err != nil || !isMachO {
		return false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if err := os.Chmod(path, info.Mode()|0o200); err != nil { // Some build scripts copy frameworks read-only.
		return false, err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false, err
	}
	if binary.BigEndian.Uint32(magic[:]) == macho.MagicFat {
		fat, err := macho.NewFatFile(f)
		if err != nil {
			return false, err
		}
		for _, arch := range fat.Arches {
			if arch.Cpu != macho.CpuArm64 {
				continue
			}
			if err := retagSlice(f, int64(arch.Offset)); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	return true, retagSlice(f, 0)
}

func hasMachOMagic(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false, nil // Shorter than any Mach-O file.
	}
	return binary.BigEndian.Uint32(magic[:]) == macho.MagicFat || binary.LittleEndian.Uint32(magic[:]) == macho.Magic64, nil
}

func retagSlice(f *os.File, offset int64) error {
	var header [32]byte
	if _, err := f.ReadAt(header[:], offset); err != nil {
		return err
	}
	commands := make([]byte, binary.LittleEndian.Uint32(header[20:]))
	if _, err := f.ReadAt(commands, offset+32); err != nil {
		return err
	}
	for pos := 0; pos+12 <= len(commands); {
		kind, size := binary.LittleEndian.Uint32(commands[pos:]), int(binary.LittleEndian.Uint32(commands[pos+4:]))
		if size < 8 {
			return errors.New("malformed Mach-O load command")
		}
		switch kind {
		case loadCommandVersionMinIphone:
			return errors.New("built for iOS 11 or older, which cannot be loaded as Mac Catalyst")
		case loadCommandBuildVersion:
			switch platform := binary.LittleEndian.Uint32(commands[pos+8:]); platform {
			case platformIOS:
				var value [4]byte
				binary.LittleEndian.PutUint32(value[:], platformMacCatalyst)
				if _, err := f.WriteAt(value[:], offset+32+int64(pos)+8); err != nil {
					return err
				}
			case platformMacCatalyst:
			default:
				return fmt.Errorf("built for platform %d instead of an iOS device", platform)
			}
		}
		pos += size
	}
	return nil
}

func readPlist(path string) (map[string]any, error) {
	// Info.plist never holds dates or data, so JSON can represent it.
	raw, err := exec.Command("plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var plist map[string]any
	return plist, json.Unmarshal(raw, &plist)
}

func writePlist(path string, plist map[string]any) error {
	raw, err := json.Marshal(plist)
	if err != nil {
		return err
	}
	cmd := exec.Command("plutil", "-convert", "binary1", "-o", path, "-")
	cmd.Stdin = strings.NewReader(string(raw))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("write %s: %w\n%s", path, err, out)
	}
	return nil
}
