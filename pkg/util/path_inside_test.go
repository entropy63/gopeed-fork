package util

// Added in this fork of Gopeed (27 December 2026).

import "testing"

func TestDoorLeavesFolder(t *testing.T) {
	for name, want := range map[string]bool{
		"":                       false,
		"film.mkv":               false,
		"folder/film.mkv":        false,
		"./folder/film.mkv":      false,
		".hidden":                false,
		"name.":                  false,
		"a..b":                   false,
		"فيلم عربي.mkv":          false,
		"..":                     true,
		".":                      true,
		"/":                      true,
		`\`:                      true,
		".. ":                    true,
		" ":                      true,
		"...":                    true,
		`..\..`:                  true,
		"../../film.mkv":         true,
		`..\..\film.mkv`:         true,
		"folder/../../film.mkv":  true,
		`folder\..\..\film.mkv`:  true,
		"folder/.. /../film.mkv": true,
		"a\x00b":                 true,
	} {
		if got := LeavesFolder(name); got != want {
			t.Errorf("LeavesFolder(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestDoorSafeFilenameIsAlwaysAnEntryOfItsFolder(t *testing.T) {
	for name, want := range map[string]string{
		"..":              "__",
		".":               "_",
		" ":               "_",
		".. ":             "___",
		"../..":           ".._..",
		"nul":             "_nul",
		"COM1.txt":        "_COM1.txt",
		"console.txt":     "console.txt",
		".gitignore":      ".gitignore",
		"فيلم عربي.mkv":   "فيلم عربي.mkv",
		"電影 – 最終版.mkv":     "電影 – 最終版.mkv",
		"/etc/passwd.txt": "_etc_passwd.txt",
	} {
		got := SafeFilename(name)
		if got != want {
			t.Errorf("SafeFilename(%q) = %q, want %q", name, got, want)
		}
		if LeavesFolder(got) {
			t.Errorf("SafeFilename(%q) = %q leads out of the folder", name, got)
		}
	}
}

func TestDoorWindowsMisreads(t *testing.T) {
	for name, want := range map[string]bool{
		"":                  false,
		"film.mkv":          false,
		"فيلم – 日本.mkv":     false,
		"console.txt":       false,
		"film.mkv:evil.exe": true,
		"C:":                true,
		"nul":               true,
		"Aux.txt":           true,
		`folder\com1`:       true,
		"folder/lpt1.txt":   true,
	} {
		if got := WindowsMisreads(name); got != want {
			t.Errorf("WindowsMisreads(%q) = %v, want %v", name, got, want)
		}
	}
}
