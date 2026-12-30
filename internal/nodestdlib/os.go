package nodestdlib

import (
	"context"
	"encoding/binary"
	"os"
	"runtime"
	"strings"

	"github.com/klarkxy/doro/mode"
)

func detectEndianness() string {
	var b [2]byte
	binary.LittleEndian.PutUint16(b[:], 0x0102)
	// On Go, native byte order can be checked cleanly via encoding/binary.NativeEndian.
	if binary.NativeEndian.Uint16(b[:]) == 0x0102 {
		return "LE"
	}
	return "BE"
}

func osTypeName(platform string) string {
	switch platform {
	case "win32":
		return "Windows_NT"
	case "darwin":
		return "Darwin"
	case "linux":
		return "Linux"
	case "freebsd":
		return "FreeBSD"
	case "openbsd":
		return "OpenBSD"
	case "sunos":
		return "SunOS"
	case "aix":
		return "AIX"
	default:
		return "Linux"
	}
}

func buildOSHostExports(opts Options) map[string]any {
	platform := opts.Platform
	arch := opts.Arch
	eol := "\n"
	devNull := "/dev/null"
	if platform == "win32" {
		eol = "\r\n"
		devNull = `\\.\nul`
	}
	numCPU := runtime.NumCPU()
	if numCPU < 1 {
		numCPU = 1
	}
	endian := detectEndianness()
	osType := osTypeName(platform)

	return map[string]any{
		"platform": platform,
		"arch":     arch,
		"eol":      eol,
		"devNull":  devNull,
		"endian":   endian,
		"type":     osType,
		"release":  "0.0.0",
		"numCPU":   int64(numCPU),
		"tmpdir": mode.NewSyncFunc("os.tmpdir", func(_ context.Context, _ []any) (any, error) {
			if strings.TrimSpace(opts.TmpDir) != "" {
				return opts.TmpDir, nil
			}
			if opts.ConfineWorkDir || !opts.HostCaps.HasFS() {
				if platform == "win32" {
					return `C:\Temp`, nil
				}
				return "/tmp", nil
			}
			return os.TempDir(), nil
		}),
		"homedir": mode.NewSyncFunc("os.homedir", func(_ context.Context, _ []any) (any, error) {
			if !opts.AllowHomeDir || opts.ConfineWorkDir {
				return "", nil
			}
			dir, err := os.UserHomeDir()
			if err != nil {
				return "", nil
			}
			return dir, nil
		}),
	}
}

const osJS = `"use strict";
const host = require("doro/internal/nodestdlib/os");

function cpus() {
  const n = Math.max(Number(host.numCPU) || 1, 1);
  const out = new Array(n);
  for (let i = 0; i < n; i++) {
    out[i] = {
      model: "doro-virtual-cpu",
      speed: 2400,
      times: { user: 0, nice: 0, sys: 0, idle: 0, irq: 0 },
    };
  }
  return out;
}

function availableParallelism() {
  return Math.max(Number(host.numCPU) || 1, 1);
}

function platform() {
  return host.platform;
}

function arch() {
  return host.arch;
}

function tmpdir() {
  return host.tmpdir();
}

function homedir() {
  return host.homedir();
}

function endianness() {
  return host.endian;
}

function type() {
  return host.type;
}

function release() {
  return host.release;
}

function hostname() {
  return "doro";
}

const constants = {
  signals: {
    SIGHUP: 1,
    SIGINT: 2,
    SIGQUIT: 3,
    SIGILL: 4,
    SIGTRAP: 5,
    SIGABRT: 6,
    SIGFPE: 8,
    SIGKILL: 9,
    SIGSEGV: 11,
    SIGPIPE: 13,
    SIGALRM: 14,
    SIGTERM: 15,
  },
  errno: {
    EPERM: 1,
    ENOENT: 2,
    ESRCH: 3,
    EINTR: 4,
    EIO: 5,
    EAGAIN: 11,
    ENOMEM: 12,
    EACCES: 13,
    EEXIST: 17,
    ENOTDIR: 20,
    EISDIR: 21,
    EINVAL: 22,
    EMFILE: 24,
    EFBIG: 27,
    ENOSPC: 28,
    EROFS: 30,
    EPIPE: 32,
    ENOTEMPTY: 39,
    ELOOP: 40,
  },
};

module.exports = {
  EOL: host.eol,
  devNull: host.devNull,
  constants,
  cpus,
  availableParallelism,
  platform,
  arch,
  tmpdir,
  homedir,
  endianness,
  type,
  release,
  hostname,
};
`
