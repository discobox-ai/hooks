package hooklaunch

import (
	"reflect"
	"testing"
)

func TestIsPlatformForm(t *testing.T) {
	tests := []struct {
		name string
		goos string
		want bool
	}{
		{"lint.ps1", "windows", true},
		{"LINT.PS1", "windows", true},
		{"lint.sh", "windows", false},
		{"lint", "windows", false},
		{"review.md", "windows", false},
		{"lint.ps1", "linux", false},
		{"Lint.Ps1", "darwin", false},
		{"lint.sh", "linux", true},
		{"lint", "darwin", true},
		{"review.md", "linux", true},
	}
	for _, tt := range tests {
		if got := IsPlatformForm(tt.name, tt.goos); got != tt.want {
			t.Errorf("IsPlatformForm(%q, %q) = %t, want %t", tt.name, tt.goos, got, tt.want)
		}
	}
}

func TestCommand(t *testing.T) {
	const ps = `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`
	tests := []struct {
		name       string
		goos       string
		systemRoot string
		path       string
		args       []string
		wantProg   string
		wantArgs   []string
	}{
		{
			name: "ps1 on windows starts Windows PowerShell from SystemRoot",
			goos: "windows", systemRoot: `C:\Windows`,
			path: `C:\repo\.discobox\hooks\lint.ps1`, args: []string{"a", "b c"},
			wantProg: ps,
			wantArgs: []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", `C:\repo\.discobox\hooks\lint.ps1`, "a", "b c"},
		},
		{
			name: "extension case is ignored on windows",
			goos: "windows", systemRoot: `D:\WINNT\`,
			path:     `C:\repo\LINT.PS1`,
			wantProg: `D:\WINNT\System32\WindowsPowerShell\v1.0\powershell.exe`,
			wantArgs: []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", `C:\repo\LINT.PS1`},
		},
		{
			name: "missing SystemRoot falls back to the default Windows directory",
			goos: "windows",
			path: `C:\repo\lint.ps1`, wantProg: ps,
			wantArgs: []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", `C:\repo\lint.ps1`},
		},
		{
			name: "other files on windows are unchanged",
			goos: "windows", systemRoot: `C:\Windows`,
			path: `C:\repo\tool.exe`, args: []string{"x"},
			wantProg: `C:\repo\tool.exe`, wantArgs: []string{"x"},
		},
		{
			name: "unix execs the hook by path",
			goos: "linux", systemRoot: "",
			path: "/repo/.discobox/hooks/lint.sh", args: []string{"x"},
			wantProg: "/repo/.discobox/hooks/lint.sh", wantArgs: []string{"x"},
		},
		{
			name:     "a ps1 path off windows is not rewritten",
			goos:     "darwin",
			path:     "/repo/lint.ps1",
			wantProg: "/repo/lint.ps1", wantArgs: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prog, args := command(tt.goos, tt.systemRoot, tt.path, tt.args)
			if prog != tt.wantProg || !reflect.DeepEqual(args, tt.wantArgs) {
				t.Fatalf("command = %q %q, want %q %q", prog, args, tt.wantProg, tt.wantArgs)
			}
		})
	}
}
