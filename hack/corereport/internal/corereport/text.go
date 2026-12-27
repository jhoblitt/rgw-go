package corereport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// mappedFiles are the files of the NT_FILE note in readelf --notes's output,
// each once, in the order they were mapped: the program first.
func mappedFiles(notes string) []string {
	_, notes, _ = strings.Cut(notes, "NT_FILE")
	var files []string
	for line := range strings.Lines(notes) {
		if file := strings.TrimSpace(line); strings.HasPrefix(file, "/") && !slices.Contains(files, file) {
			files = append(files, file)
		}
	}
	return files
}

// ownerFormat has rpm name the package that owns a file, as cephPackages reads
// it.
const ownerFormat = `%{NAME} %{EPOCHNUM} %{VERSION} %{RELEASE} %{ARCH} %{SOURCERPM}\n`

// rpmPackage is a package at its exact build.
type rpmPackage struct {
	name, epoch, version, release, arch string
}

// cephPackages are the packages in owners that were built from Ceph's source,
// each once.
func cephPackages(owners string) []rpmPackage {
	var pkgs []rpmPackage
	for line := range strings.Lines(owners) {
		f := strings.Fields(line)
		if len(f) != 6 || !strings.HasPrefix(f[5], "ceph-"+f[2]+"-") {
			continue
		}
		if p := (rpmPackage{f[0], f[1], f[2], f[3], f[4]}); !slices.Contains(pkgs, p) {
			pkgs = append(pkgs, p)
		}
	}
	return pkgs
}

// debuginfo is the package of p's debuginfo, at p's own build, which is the one
// whose build ids match.
func (p rpmPackage) debuginfo() string {
	return fmt.Sprintf("%s-debuginfo-%s:%s-%s.%s", p.name, p.epoch, p.version, p.release, p.arch)
}

// source are dnf's arguments that install p's debuginfo from the repository of
// its release, which the image does not name (Containerfile.builder takes
// librados-devel from there too).
func (p rpmPackage) source() []string {
	const site = "https://download.ceph.com"
	_, dist, _ := strings.Cut(p.release, ".")
	return []string{
		fmt.Sprintf("--repofrompath=ceph,%s/rpm-%s/%s/%s", site, p.version, dist, p.arch),
		"--setopt=ceph.gpgcheck=1", "--setopt=ceph.gpgkey=" + site + "/keys/release.asc",
		p.debuginfo(),
	}
}

var (
	// dnfError is a line of dnf's that says why it failed.
	dnfError = regexp.MustCompile(`^(Error: |Errors during downloading |No match for argument: |\s+(- )?(Cannot download |Curl error |Status code: ))`)
	// fetchFailure is dnf's failure to reach a repository or to download from it. An
	// address that is wrong reads the same as a mirror that is down.
	fetchFailure = regexp.MustCompile(`Failed to download |Cannot download |Errors? (during )?downloading |Curl error `)
)

// dnfErrors are the lines of out, dnf's output, that say why it failed.
func dnfErrors(out string) string {
	var said []string
	for line := range strings.Lines(out) {
		if line = strings.TrimRight(line, " \r\n"); dnfError.MatchString(line) {
			said = append(said, line)
		}
	}
	return strings.Join(said, "\n")
}

// gdbArgs have gdb print the libraries core had loaded and the backtrace of
// every thread, with no argument of a frame: one of a client's authentication
// can be a key.
func gdbArgs(program, core string) []string {
	args := []string{"gdb", "--batch", "--nx", "-q"}
	for _, c := range []string{
		"set debuginfod enabled off",
		"set pagination off",
		"set width 0",
		"set print frame-arguments presence",
		"set print entry-values no",
		"file " + program,
		"core-file " + core,
		"info sharedlibrary",
		"thread apply all bt",
	} {
		args = append(args, "-ex", c)
	}
	return args
}

var (
	// kept are the lines of gdb's output that a report keeps.
	kept  = regexp.MustCompile(`^(#\d+ |Thread \d+ \(|Program terminated with signal |\[Current thread is |From +To +Syms Read|0x[0-9a-f]+ +0x[0-9a-f]+ +(Yes|No)|\(\*\): )`)
	frame = regexp.MustCompile(`^#\d+ `)
	// bare is a frame that shows no argument: its last parentheses hold
	// nothing, or say only that there are some. The name before them can have
	// parentheses of its own.
	bare = regexp.MustCompile(`\((\.{3})?\)( (from|at) \S+)?$|<signal handler called>$`)
)

// frames are the lines of out, gdb's output, that name threads, frames and
// libraries. gdb also prints the command line the core was made by, which can
// hold a secret key, so what is not known to be safe is left out.
func frames(out string) string {
	var b strings.Builder
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, " \r\n")
		switch {
		case !kept.MatchString(line):
			continue
		case frame.MatchString(line) && !bare.MatchString(line):
			line = frame.FindString(line) + "(left out: it shows more than a name)"
		case strings.HasPrefix(line, "Thread "):
			b.WriteByte('\n')
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

var (
	// s3Secret is a run of exactly 40 letters and digits, as radosgw and rgw-go
	// generate a secret key. A symbol can have such a run too, so it is cut and
	// the report stays.
	s3Secret = regexp.MustCompile(`[A-Za-z0-9]+`)
	// cephxKey is a cephx key in either encoding Squid and Tentacle create, AES
	// or AES256KRB5, and keyLine a keyring's line.
	cephxKey = regexp.MustCompile(`AQ[A-Za-z0-9+/]{36}==|Ag[A-Za-z0-9+/]{57}=`)
	keyLine  = regexp.MustCompile(`(?i)\bkey *= *\S`)

	word = regexp.MustCompile(`\S+`)
	// flag is a word that starts as a flag does, whatever quote or bracket opens
	// it.
	flag = regexp.MustCompile("^[\"'`(\\[]*--?[A-Za-z0-9]")
)

const redacted = "<redacted>"

// withoutValues is text with the value of every flag cut, in --flag=value and
// in --flag value, since any flag's can be a secret. The word after a flag is
// cut even when it looks like a flag, as a value may, and so is the one after
// that then. A value that is quoted, or escapes a space, is cut to its end, and
// one whose quote is never closed takes the rest of the text with it.
func withoutValues(text string) string {
	isValue, end := false, "" // end is the quote that closes the value the words are in
	open := func(value string) {
		if value != "" && strings.ContainsRune(`"'`, rune(value[0])) && !strings.Contains(value[1:], value[:1]) {
			end = value[:1]
		}
	}
	return word.ReplaceAllStringFunc(text, func(w string) string {
		if end != "" {
			if strings.Contains(w, end) {
				end = ""
			}
			return redacted
		}
		name, value, joined := strings.Cut(w, "=")
		isFlag, escaped := flag.MatchString(w), strings.HasSuffix(w, `\`)
		switch {
		case isValue:
			open(w)
			isValue = escaped || isFlag && !joined
			return redacted
		case isFlag && joined:
			open(value)
			isValue = escaped
			return name + "=" + redacted
		}
		isValue = isFlag
		return w
	})
}

// clean is text with every flag's value and every run of 40 letters and digits
// cut. It fails for a text that holds a cephx key, a keyring's line or one of
// keys, without saying which text that was. The name of a function that handles
// keys is none of these.
func clean(text string, keys []string) (string, error) {
	for _, k := range keys {
		if strings.Contains(text, k) {
			return "", errors.New("the report holds a key of the cluster's")
		}
	}
	if cephxKey.MatchString(text) {
		return "", errors.New("the report holds what looks like a cephx key")
	}
	if keyLine.MatchString(text) {
		return "", errors.New("the report holds what looks like a line of a keyring")
	}
	return s3Secret.ReplaceAllStringFunc(withoutValues(text), func(run string) string {
		if len(run) == 40 {
			return redacted
		}
		return run
	}), nil
}

// knownKeys are the keys that dir, a cluster's client config, holds: each
// keyring's, and the secret keys of the users make populate made. It fails when
// there is no keyring, since a report could then not be checked against it.
func knownKeys(dir string) ([]string, error) {
	keyrings, err := filepath.Glob(filepath.Join(dir, "*.keyring"))
	if err != nil {
		return nil, fmt.Errorf("listing the cluster's keyrings: %w", err)
	}
	var keys []string
	for _, k := range keyrings {
		data, readErr := os.ReadFile(k) //nolint:gosec // the cluster's client config
		if readErr != nil {
			return nil, fmt.Errorf("reading a keyring to check the report against: %w", readErr)
		}
		for line := range strings.Lines(string(data)) {
			if name, value, ok := strings.Cut(line, "="); ok && strings.TrimSpace(name) == "key" {
				keys = append(keys, strings.TrimSpace(value))
			}
		}
	}
	keys = slices.DeleteFunc(keys, func(k string) bool { return k == "" })
	if len(keys) == 0 {
		return nil, fmt.Errorf("%s holds no key to check the report against", dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json")) //nolint:gosec // the cluster's client config
	if errors.Is(err, fs.ErrNotExist) {
		return keys, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the users' keys to check the report against: %w", err)
	}
	var manifest struct {
		Users []struct {
			SecretKey string `json:"secret_key"`
		} `json:"users"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("reading the users' keys to check the report against: %w", err)
	}
	for _, u := range manifest.Users {
		if u.SecretKey != "" {
			keys = append(keys, u.SecretKey)
		}
	}
	return keys, nil
}
