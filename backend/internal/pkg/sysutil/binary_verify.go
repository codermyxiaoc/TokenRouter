package sysutil

import (
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const binaryVerifySmokeTimeout = 15 * time.Second

// VerifyBinaryForCurrentPlatform 验证普通文件的可执行格式、操作系统和处理器架构。
func VerifyBinaryForCurrentPlatform(path string) error {
	return VerifyBinaryForPlatform(path, runtime.GOOS, runtime.GOARCH)
}

// VerifyBinaryForPlatform 校验目标平台的可执行文件格式。
func VerifyBinaryForPlatform(path, targetGOOS, targetGOARCH string) error {
	cleanPath := filepath.Clean(strings.TrimSpace(path))
	if cleanPath == "" || cleanPath == "." {
		return fmt.Errorf("empty binary path")
	}
	info, err := os.Stat(cleanPath)
	if err != nil {
		return fmt.Errorf("stat binary: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("binary path %s is not a regular file", cleanPath)
	}
	if info.Size() < 64 {
		return fmt.Errorf("binary %s is truncated (%d bytes)", cleanPath, info.Size())
	}

	switch targetGOOS {
	case "linux", "freebsd", "netbsd", "openbsd", "dragonfly", "solaris":
		return verifyELFBinary(cleanPath, targetGOOS, targetGOARCH)
	case "darwin":
		return verifyMachOBinary(cleanPath, targetGOARCH)
	case "windows":
		return verifyPEBinary(cleanPath, targetGOARCH)
	default:
		return nil
	}
}

// VerifyBinaryRunnable 在替换当前程序前按本机架构校验文件，并用 -version 实际试运行。
func VerifyBinaryRunnable(ctx context.Context, path string) error {
	cleanPath, err := filepath.Abs(filepath.Clean(strings.TrimSpace(path)))
	if err != nil {
		return fmt.Errorf("resolve binary path: %w", err)
	}
	if err := VerifyBinaryForCurrentPlatform(cleanPath); err != nil {
		return err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	smokeCtx, cancel := context.WithTimeout(ctx, binaryVerifySmokeTimeout)
	defer cancel()

	//nolint:gosec // G204 已核对安装包与当前平台，并固定使用绝对路径和版本参数。
	cmd := exec.CommandContext(smokeCtx, cleanPath, "-version")
	cmd.Env = CleanSupervisorEnv(os.Environ())
	if err := cmd.Run(); err != nil {
		// 不把待升级程序的输出带入后台错误响应。
		return fmt.Errorf("binary preflight execution failed: %w", err)
	}
	return nil
}

// CleanSupervisorEnv 移除进程间握手变量，避免子进程探测继承旧状态。
func CleanSupervisorEnv(environ []string) []string {
	filtered := make([]string, 0, len(environ))
	for _, kv := range environ {
		if strings.HasPrefix(kv, "SUB2API_WORKER=") ||
			strings.HasPrefix(kv, "SUB2API_WORKER_GENERATION=") ||
			strings.HasPrefix(kv, "SUB2API_SKIP_STARTUP_SLOT_CLEANUP=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	return filtered
}

func verifyELFBinary(path, targetGOOS, targetGOARCH string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("invalid ELF binary for %s/%s: %w", targetGOOS, targetGOARCH, err)
	}
	defer func() { _ = f.Close() }()

	if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return fmt.Errorf("unexpected ELF type %v (expected executable)", f.Type)
	}

	expectedMachine, checkEndian, expectedEndian := expectedELFMachine(targetGOARCH)
	if expectedMachine != elf.EM_NONE && f.Machine != expectedMachine {
		return fmt.Errorf("ELF architecture mismatch: binary is %v, host requires %s (%v)", f.Machine, targetGOARCH, expectedMachine)
	}
	if checkEndian && f.Data != expectedEndian {
		return fmt.Errorf("ELF endianness mismatch for %s: got %v, want %v", targetGOARCH, f.Data, expectedEndian)
	}
	return nil
}

func expectedELFMachine(goarch string) (elf.Machine, bool, elf.Data) {
	switch goarch {
	case "amd64":
		return elf.EM_X86_64, true, elf.ELFDATA2LSB
	case "arm64":
		return elf.EM_AARCH64, true, elf.ELFDATA2LSB
	case "386":
		return elf.EM_386, true, elf.ELFDATA2LSB
	case "arm":
		return elf.EM_ARM, true, elf.ELFDATA2LSB
	case "riscv64":
		return elf.EM_RISCV, true, elf.ELFDATA2LSB
	case "loong64":
		return elf.EM_LOONGARCH, true, elf.ELFDATA2LSB
	case "s390x":
		return elf.EM_S390, true, elf.ELFDATA2MSB
	case "ppc64":
		return elf.EM_PPC64, true, elf.ELFDATA2MSB
	case "ppc64le":
		return elf.EM_PPC64, true, elf.ELFDATA2LSB
	case "mips", "mips64":
		return elf.EM_MIPS, true, elf.ELFDATA2MSB
	case "mipsle", "mips64le":
		return elf.EM_MIPS, true, elf.ELFDATA2LSB
	default:
		return elf.EM_NONE, false, elf.ELFDATANONE
	}
}

func verifyMachOBinary(path, targetGOARCH string) error {
	expectedCPU, known := expectedMachOCPU(targetGOARCH)

	if f, err := macho.Open(path); err == nil {
		defer func() { _ = f.Close() }()
		if f.Type != macho.TypeExec {
			return fmt.Errorf("unexpected Mach-O type %v (expected executable)", f.Type)
		}
		if known && f.Cpu != expectedCPU {
			return fmt.Errorf("Mach-O architecture mismatch: binary is %v, host requires %s (%v)", f.Cpu, targetGOARCH, expectedCPU)
		}
		return nil
	}

	fat, fatErr := macho.OpenFat(path)
	if fatErr != nil {
		return fmt.Errorf("invalid Mach-O binary for darwin/%s: %w", targetGOARCH, fatErr)
	}
	defer func() { _ = fat.Close() }()

	for _, arch := range fat.Arches {
		if arch.Type != macho.TypeExec {
			continue
		}
		if !known || arch.Cpu == expectedCPU {
			return nil
		}
	}
	return fmt.Errorf("universal Mach-O binary lacks executable slice for darwin/%s", targetGOARCH)
}

func expectedMachOCPU(goarch string) (macho.Cpu, bool) {
	switch goarch {
	case "amd64":
		return macho.CpuAmd64, true
	case "arm64":
		return macho.CpuArm64, true
	case "386":
		return macho.Cpu386, true
	case "arm":
		return macho.CpuArm, true
	default:
		return 0, false
	}
}

func verifyPEBinary(path, targetGOARCH string) error {
	f, err := pe.Open(path)
	if err != nil {
		return fmt.Errorf("invalid Windows PE binary for windows/%s: %w", targetGOARCH, err)
	}
	defer func() { _ = f.Close() }()

	expectedMachine, known := expectedPEMachine(targetGOARCH)
	if known && f.Machine != expectedMachine {
		return fmt.Errorf("PE architecture mismatch: binary machine=0x%x, host requires %s (0x%x)", f.Machine, targetGOARCH, expectedMachine)
	}
	return nil
}

func expectedPEMachine(goarch string) (uint16, bool) {
	switch goarch {
	case "amd64":
		return pe.IMAGE_FILE_MACHINE_AMD64, true
	case "arm64":
		return pe.IMAGE_FILE_MACHINE_ARM64, true
	case "386":
		return pe.IMAGE_FILE_MACHINE_I386, true
	case "arm":
		return pe.IMAGE_FILE_MACHINE_ARMNT, true
	default:
		return 0, false
	}
}
