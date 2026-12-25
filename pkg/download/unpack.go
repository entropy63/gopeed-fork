package download

// Added in this fork of Gopeed (25 December 2026): unpacking that never overwrites and never
// deletes for good. Everything is written into a new staging folder next to the archive, checked,
// and only then moved into place under a free name.

import (
	stdzip "archive/zip"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bodgit/sevenzip"
	"github.com/mholt/archives"
	"github.com/nwaples/rardecode/v2"
	yeka "github.com/yeka/zip"
	"golang.org/x/text/encoding/simplifiedchinese"
)

var (
	ErrUnpackPasswordNeeded = errors.New("this archive needs a password")
	ErrUnpackWrongPassword  = errors.New("wrong password")
	ErrUnpackUnsafe         = errors.New("the archive tries to write outside its folder, so nothing was unpacked")
	ErrUnpackUnsupported    = errors.New("this kind of split zip is not supported")
)

// recycleFile is replaced in tests.
var recycleFile = platformRecycle

type unpackResult struct {
	// Output is the folder (or single file) that now holds the result.
	Output string
	// Volumes are the files the archive is made of.
	Volumes []string
	// KeepReason says why the archive must not be removed. Empty when it may be.
	KeepReason string
}

type unpackProgress func(done, total int)

// unpackStage is the new folder that every format writes into.
type unpackStage struct {
	root      string
	files     map[string]int64
	leftOut   bool
	unchecked bool
}

var windowsDeviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9¹²³]|lpt[0-9¹²³]|conin\$|conout\$)$`)

// safeRelative turns a name from an archive into a path that stays inside the folder.
func safeRelative(name string) (string, bool) {
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) {
		return "", false
	}
	if len(name) >= 2 && name[1] == ':' {
		return "", false
	}
	var parts []string
	for _, part := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == "." {
			continue
		}
		// Windows drops trailing dots and spaces, so ".. " would mean "..".
		clean := strings.TrimRight(part, ". ")
		if clean == "" {
			return "", false
		}
		clean = strings.Map(func(r rune) rune {
			if r < 32 || strings.ContainsRune(`<>:"|?*`, r) {
				return '_'
			}
			return r
		}, clean)
		stem, _, _ := strings.Cut(clean, ".")
		if windowsDeviceName.MatchString(strings.TrimRight(stem, " ")) {
			clean = "_" + clean
		}
		parts = append(parts, clean)
	}
	return filepath.Join(parts...), true
}

// numberedName returns name, or "name (2)", "name (3)", ...: the first that is not taken.
func numberedName(name string, isDir bool, taken func(string) bool) string {
	if !taken(name) {
		return name
	}
	ext := ""
	if i := strings.LastIndex(name, "."); i > 0 && !isDir {
		ext = name[i:]
	}
	stem := strings.TrimSuffix(name, ext)
	for n := 2; ; n++ {
		if candidate := stem + " (" + strconv.Itoa(n) + ")" + ext; !taken(candidate) {
			return candidate
		}
	}
}

func pathTaken(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

func (s *unpackStage) dir(name string) error {
	rel, ok := safeRelative(name)
	if !ok {
		return ErrUnpackUnsafe
	}
	return os.MkdirAll(filepath.Join(s.root, rel), 0o755)
}

// write stores one entry. size is what the archive declares (-1 if unknown) and crc its
// checksum (0 if the format checks it itself or has none).
func (s *unpackStage) write(name string, from io.Reader, size int64, crc uint32, modified time.Time) error {
	rel, ok := safeRelative(name)
	if !ok || rel == "" {
		return ErrUnpackUnsafe
	}
	parent := filepath.Join(s.root, filepath.Dir(rel))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	// A second entry of the same name gets a number instead of replacing the first.
	base := numberedName(filepath.Base(rel), false, func(n string) bool { return pathTaken(filepath.Join(parent, n)) })
	path := filepath.Join(parent, base)
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	sum := crc32.NewIEEE()
	written, err := io.Copy(io.MultiWriter(out, sum), from)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if size >= 0 && written != size || crc != 0 && sum.Sum32() != crc {
		return fmt.Errorf("%s is damaged", name)
	}
	if !modified.IsZero() {
		_ = os.Chtimes(path, modified, modified)
	}
	s.files[path] = written
	return nil
}

// place moves the result next to the archive: one item at the top as itself, several inside a
// folder named after the archive.
func (s *unpackStage) place(destDir, base string) (string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return "", err
	}
	from, name, isDir := s.root, base, true
	if len(entries) == 1 {
		from, name, isDir = filepath.Join(s.root, entries[0].Name()), entries[0].Name(), entries[0].IsDir()
	}
	for try := 0; ; try++ {
		to := filepath.Join(destDir, numberedName(name, isDir, func(n string) bool { return pathTaken(filepath.Join(destDir, n)) }))
		if err = renameNoReplace(from, to); err == nil {
			return to, nil
		}
		if try == 4 {
			return "", err
		}
		// An antivirus may still be looking at a new file.
		time.Sleep(200 * time.Millisecond)
	}
}

var (
	rarPartName = regexp.MustCompile(`(?i)^(.*)\.part(\d+)\.rar$`)
	rarOldPart  = regexp.MustCompile(`(?i)^(.*)\.[rs]\d\d$`)
	numberPart  = regexp.MustCompile(`(?i)^(.*\.(?:7z|zip))\.(\d{3})$`)
)

// firstVolume returns the file that has to be opened for the archive path belongs to, and
// false when path is not something we unpack.
func firstVolume(path string) (string, bool) {
	name := filepath.Base(path)
	dir := filepath.Dir(path)
	lower := strings.ToLower(name)
	if m := rarPartName.FindStringSubmatch(name); m != nil {
		for _, width := range []int{len(m[2]), 1, 2, 3} {
			candidate := filepath.Join(dir, fmt.Sprintf("%s.part%0*d.rar", m[1], width, 1))
			if pathTaken(candidate) {
				return candidate, true
			}
		}
		return filepath.Join(dir, fmt.Sprintf("%s.part%0*d.rar", m[1], len(m[2]), 1)), true
	}
	if m := rarOldPart.FindStringSubmatch(name); m != nil {
		return filepath.Join(dir, m[1]+".rar"), true
	}
	if m := numberPart.FindStringSubmatch(name); m != nil {
		return filepath.Join(dir, m[1]+".001"), true
	}
	return path, isArchiveFile(lower)
}

// volumesByName lists the files that make up the archive starting at first.
func volumesByName(first string) []string {
	name := filepath.Base(first)
	dir := filepath.Dir(first)
	volumes := []string{first}
	var next func(int) string
	if m := rarPartName.FindStringSubmatch(name); m != nil {
		next = func(i int) string { return fmt.Sprintf("%s.part%0*d.rar", m[1], len(m[2]), i+2) }
	} else if m := numberPart.FindStringSubmatch(name); m != nil {
		next = func(i int) string { return fmt.Sprintf("%s.%03d", m[1], i+2) }
	} else if strings.HasSuffix(strings.ToLower(name), ".rar") {
		stem := name[:len(name)-4]
		next = func(i int) string { return fmt.Sprintf("%s.r%02d", stem, i) }
	} else {
		return volumes
	}
	for i := 0; i < 999; i++ {
		part := filepath.Join(dir, next(i))
		if !pathTaken(part) {
			break
		}
		volumes = append(volumes, part)
	}
	return volumes
}

var tarEndings = []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.lz4", ".tar.sz", ".tar.zst"}

// archiveBaseName is the archive's name without its endings.
func archiveBaseName(first string) string {
	name := filepath.Base(first)
	if m := rarPartName.FindStringSubmatch(name); m != nil {
		name = m[1]
	} else {
		if m := numberPart.FindStringSubmatch(name); m != nil {
			name = m[1]
		}
		lower := strings.ToLower(name)
		cut := len(filepath.Ext(name))
		for _, ending := range tarEndings {
			if strings.HasSuffix(lower, ending) {
				cut = len(ending)
			}
		}
		name = name[:len(name)-cut]
	}
	if clean, ok := safeRelative(name); ok && clean != "" {
		return clean
	}
	return "Unpacked"
}

type archiveFormat int

const (
	formatOther archiveFormat = iota
	formatZip
	format7z
	formatRar
)

// formatOf trusts the content over the ending for zip, 7z and RAR.
func formatOf(first string) archiveFormat {
	lower := strings.ToLower(first)
	for _, ending := range tarEndings {
		if strings.HasSuffix(lower, ending) {
			return formatOther
		}
	}
	head := make([]byte, 6)
	if f, err := os.Open(first); err == nil {
		_, _ = io.ReadFull(f, head)
		f.Close()
	}
	switch {
	case string(head[:2]) == "PK":
		return formatZip
	case string(head) == "7z\xbc\xaf\x27\x1c":
		return format7z
	case string(head) == "Rar!\x1a\x07":
		return formatRar
	}
	switch {
	case strings.HasSuffix(lower, ".zip"), strings.HasSuffix(lower, ".zip.001"):
		return formatZip
	case strings.HasSuffix(lower, ".7z"), strings.HasSuffix(lower, ".7z.001"):
		return format7z
	case strings.HasSuffix(lower, ".rar"):
		return formatRar
	}
	return formatOther
}

// openZip gives a reader over a zip, joining .zip.001 parts.
func openZip(first string) (io.ReaderAt, int64, io.Closer, error) {
	if strings.HasSuffix(strings.ToLower(first), ".zip.001") {
		reader := newMultiPartFileReader(volumesByName(first))
		if err := reader.init(); err != nil {
			return nil, 0, nil, err
		}
		return reader, reader.totalSize, reader, nil
	}
	if stem := strings.TrimSuffix(first, filepath.Ext(first)); pathTaken(stem+".z01") || pathTaken(stem+".Z01") {
		return nil, 0, nil, ErrUnpackUnsupported
	}
	file, err := os.Open(first)
	if err != nil {
		return nil, 0, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, 0, nil, err
	}
	return file, info.Size(), file, nil
}

func zipIsEncrypted(reader io.ReaderAt, size int64) (bool, error) {
	z, err := stdzip.NewReader(reader, size)
	if err != nil {
		return false, err
	}
	for _, f := range z.File {
		if f.Flags&1 != 0 {
			return true, nil
		}
	}
	return false, nil
}

// zipName decodes names that older Windows tools stored without UTF-8.
func zipName(name string) string {
	if utf8.ValidString(name) {
		return name
	}
	if decoded, err := simplifiedchinese.GB18030.NewDecoder().String(name); err == nil {
		return decoded
	}
	return strings.ToValidUTF8(name, "_")
}

// passwordError recognises a wrong password, which zip reports only while reading.
func zipPasswordError(err error) error {
	if errors.Is(err, yeka.ErrPassword) || errors.Is(err, yeka.ErrChecksum) || errors.Is(err, yeka.ErrAuthentication) ||
		err != nil && strings.HasPrefix(err.Error(), "flate:") {
		return ErrUnpackWrongPassword
	}
	return err
}

// checkPassword fails before anything is queued when a password is missing or wrong.
func checkPassword(first, password string) error {
	switch formatOf(first) {
	case formatZip:
		reader, size, closer, err := openZip(first)
		if err != nil {
			return err
		}
		defer closer.Close()
		encrypted, err := zipIsEncrypted(reader, size)
		if err != nil || !encrypted {
			return err
		}
		if password == "" {
			return ErrUnpackPasswordNeeded
		}
		z, err := yeka.NewReader(reader, size)
		if err != nil {
			return err
		}
		var smallest *yeka.File
		for _, f := range z.File {
			if f.IsEncrypted() && !f.FileInfo().IsDir() && (smallest == nil || f.UncompressedSize64 < smallest.UncompressedSize64) {
				smallest = f
			}
		}
		if smallest == nil {
			return nil
		}
		smallest.SetPassword(password)
		content, err := smallest.Open()
		if err != nil {
			return zipPasswordError(err)
		}
		defer content.Close()
		_, err = io.Copy(io.Discard, content)
		return zipPasswordError(err)
	case format7z:
		z, err := sevenzip.OpenReaderWithPassword(first, password)
		if err != nil {
			return sevenZipError(err, password)
		}
		defer z.Close()
		var smallest *sevenzip.File
		for _, f := range z.File {
			if !f.FileInfo().IsDir() && f.UncompressedSize > 0 && (smallest == nil || f.UncompressedSize < smallest.UncompressedSize) {
				smallest = f
			}
		}
		if smallest == nil {
			return nil
		}
		content, err := smallest.Open()
		if err != nil {
			return sevenZipError(err, password)
		}
		defer content.Close()
		sum := crc32.NewIEEE()
		if _, err = io.Copy(sum, content); err != nil {
			return sevenZipError(err, password)
		}
		if smallest.CRC32 != 0 && sum.Sum32() != smallest.CRC32 {
			return sevenZipError(&sevenzip.ReadError{Encrypted: true, Err: errors.New("checksum")}, password)
		}
		return nil
	case formatRar:
		r, err := rardecode.OpenReader(first, rardecode.Password(password))
		if err != nil {
			return rarError(err, password)
		}
		defer r.Close()
		header, err := r.Next()
		for err == nil && header.IsDir {
			header, err = r.Next()
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return rarError(err, password)
		}
		if header.Encrypted && password == "" {
			return ErrUnpackPasswordNeeded
		}
	}
	return nil
}

func sevenZipError(err error, password string) error {
	var read *sevenzip.ReadError
	if errors.As(err, &read) && read.Encrypted {
		if password == "" {
			return ErrUnpackPasswordNeeded
		}
		return ErrUnpackWrongPassword
	}
	return err
}

func rarError(err error, password string) error {
	switch {
	case errors.Is(err, rardecode.ErrArchiveEncrypted), errors.Is(err, rardecode.ErrArchivedFileEncrypted):
		return ErrUnpackPasswordNeeded
	case errors.Is(err, rardecode.ErrBadPassword):
		if password == "" {
			return ErrUnpackPasswordNeeded
		}
		return ErrUnpackWrongPassword
	}
	return err
}

func extractZip(stage *unpackStage, first, password string, progress unpackProgress) error {
	reader, size, closer, err := openZip(first)
	if err != nil {
		return err
	}
	defer closer.Close()
	encrypted, err := zipIsEncrypted(reader, size)
	if err != nil {
		return err
	}
	if !encrypted {
		z, err := stdzip.NewReader(reader, size)
		if err != nil {
			return err
		}
		total, done := len(z.File), 0
		// mholt/archives knows more compression methods than the standard library.
		format := newZipFormat()
		return format.Extract(context.Background(), io.NewSectionReader(reader, 0, size), func(_ context.Context, f archives.FileInfo) error {
			done++
			progress(done, total)
			return stageEntry(stage, f)
		})
	}
	if password == "" {
		return ErrUnpackPasswordNeeded
	}
	z, err := yeka.NewReader(reader, size)
	if err != nil {
		return err
	}
	for i, f := range z.File {
		name := zipName(f.Name)
		switch {
		case f.FileInfo().IsDir():
			err = stage.dir(name)
		case f.Mode()&fs.ModeSymlink != 0:
			stage.leftOut = true
		default:
			if f.IsEncrypted() {
				f.SetPassword(password)
			}
			var content io.ReadCloser
			if content, err = f.Open(); err == nil {
				err = stage.write(name, content, int64(f.UncompressedSize64), 0, f.ModTime())
				content.Close()
			}
			err = zipPasswordError(err)
		}
		if err != nil {
			return err
		}
		progress(i+1, len(z.File))
	}
	return nil
}

// stageEntry writes one entry that mholt/archives hands out (plain zip and tar).
func stageEntry(stage *unpackStage, f archives.FileInfo) error {
	if f.IsDir() {
		return stage.dir(f.NameInArchive)
	}
	// Links and devices are never created.
	if f.LinkTarget != "" || !f.Mode().IsRegular() {
		stage.leftOut = true
		return nil
	}
	content, err := f.Open()
	if err != nil {
		return err
	}
	defer content.Close()
	return stage.write(f.NameInArchive, content, f.Size(), 0, f.ModTime())
}

func extract7z(stage *unpackStage, first, password string, progress unpackProgress) ([]string, error) {
	z, err := sevenzip.OpenReaderWithPassword(first, password)
	if err != nil {
		return nil, sevenZipError(err, password)
	}
	defer z.Close()
	for i, f := range z.File {
		switch {
		case f.FileInfo().IsDir():
			err = stage.dir(f.Name)
		case !f.Mode().IsRegular():
			stage.leftOut = true
		default:
			var content io.ReadCloser
			if content, err = f.Open(); err == nil {
				if f.CRC32 == 0 && f.UncompressedSize > 0 {
					stage.unchecked = true
				}
				err = stage.write(f.Name, content, int64(f.UncompressedSize), f.CRC32, f.Modified)
				content.Close()
			}
			if err != nil {
				err = sevenZipError(err, password)
			}
		}
		if err != nil {
			return nil, err
		}
		progress(i+1, len(z.File))
	}
	return z.Volumes(), nil
}

func extractRar(stage *unpackStage, first, password string, progress unpackProgress) ([]string, error) {
	r, err := rardecode.OpenReader(first, rardecode.Password(password))
	if err != nil {
		return nil, rarError(err, password)
	}
	defer r.Close()
	for n := 1; ; n++ {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			return r.Volumes(), nil
		}
		if err != nil {
			return nil, rarError(err, password)
		}
		switch {
		case header.IsDir:
			err = stage.dir(header.Name)
		case !header.Mode().IsRegular():
			stage.leftOut = true
		default:
			size := header.UnPackedSize
			if header.UnKnownSize {
				size = -1
			}
			err = stage.write(header.Name, r, size, 0, header.ModificationTime)
		}
		if err != nil {
			return nil, rarError(err, password)
		}
		// RAR has no list up front, so only the count of finished entries is known.
		progress(n, n+1)
	}
}

// Formats whose reading fails on a damaged file. The others are unpacked but never removed.
var checkedEndings = []string{".gz", ".bz2", ".xz", ".tgz", ".tbz2", ".txz"}

func extractOther(stage *unpackStage, first string, progress unpackProgress) error {
	lower := strings.ToLower(first)
	checked := false
	for _, ending := range checkedEndings {
		checked = checked || strings.HasSuffix(lower, ending)
	}
	stage.unchecked = !checked

	file, err := os.Open(first)
	if err != nil {
		return err
	}
	defer file.Close()
	format, input, err := archives.Identify(context.Background(), first, file)
	if err != nil {
		return err
	}
	// A compressed tar stops reading before the checksum at its end, so read it through once.
	if compressed, ok := format.(archives.CompressedArchive); ok && compressed.Compression != nil && checked {
		if err := verifyStream(compressed.Compression, first); err != nil {
			return err
		}
	}
	switch f := format.(type) {
	case archives.Extractor:
		n := 0
		return f.Extract(context.Background(), input, func(_ context.Context, info archives.FileInfo) error {
			n++
			progress(n, n+1)
			return stageEntry(stage, info)
		})
	case archives.Decompressor:
		content, err := f.OpenReader(input)
		if err != nil {
			return err
		}
		defer content.Close()
		name := filepath.Base(first)
		progress(0, 1)
		return stage.write(strings.TrimSuffix(name, filepath.Ext(name)), content, -1, 0, time.Time{})
	}
	return errors.New("this type of file is not supported")
}

func verifyStream(compression archives.Decompressor, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	content, err := compression.OpenReader(file)
	if err != nil {
		return err
	}
	defer content.Close()
	_, err = io.Copy(io.Discard, content)
	return err
}

type fileStamp struct {
	size     int64
	modified time.Time
}

func stampsOf(paths []string) []fileStamp {
	stamps := make([]fileStamp, len(paths))
	for i, path := range paths {
		if info, err := os.Stat(path); err == nil {
			stamps[i] = fileStamp{info.Size(), info.ModTime()}
		}
	}
	return stamps
}

// unpackArchive unpacks the archive starting at first into its own folder. Nothing that was
// already there is changed, and after a failure nothing is left behind.
func unpackArchive(first, password string, progress unpackProgress) (*unpackResult, error) {
	if progress == nil {
		progress = func(int, int) {}
	}
	if !pathTaken(first) {
		return nil, fmt.Errorf("%s is missing", filepath.Base(first))
	}
	destDir := filepath.Dir(first)
	root, err := os.MkdirTemp(destDir, ".unpacking-*")
	if err != nil {
		return nil, err
	}
	// After a single item was moved out the folder is empty; after a failure it holds only
	// what this run wrote.
	defer os.RemoveAll(root)
	stage := &unpackStage{root: root, files: map[string]int64{}}

	volumes := volumesByName(first)
	before := stampsOf(volumes)

	var read []string
	switch formatOf(first) {
	case formatZip:
		err = extractZip(stage, first, password, progress)
	case format7z:
		read, err = extract7z(stage, first, password, progress)
	case formatRar:
		read, err = extractRar(stage, first, password, progress)
	default:
		err = extractOther(stage, first, progress)
	}
	if err != nil {
		return nil, err
	}

	result := &unpackResult{Volumes: volumes}
	// Something (an antivirus, say) may have removed or cut a file meanwhile.
	for path, size := range stage.files {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != size {
			return nil, fmt.Errorf("%s changed while unpacking", filepath.Base(path))
		}
	}
	markFromInternet(first, stage.files)

	switch after := stampsOf(volumes); {
	case fmt.Sprint(before) != fmt.Sprint(after):
		result.KeepReason = "The archive changed while it was being unpacked, so it was kept."
	case len(read) > len(volumes):
		result.KeepReason = "The archive has parts with unexpected names, so it was kept."
	case stage.leftOut:
		result.KeepReason = "Some items (links) were left out, so the archive was kept."
	case stage.unchecked:
		result.KeepReason = "This format has no checksum to check the files by, so the archive was kept."
	case len(stage.files) == 0:
		result.KeepReason = "There are no files in it, so it was kept."
	}

	if result.Output, err = stage.place(destDir, archiveBaseName(first)); err != nil {
		return nil, err
	}
	progress(1, 1)
	return result, nil
}

// removeArchive moves the parts to the Recycle Bin and says why if any had to stay.
func removeArchive(volumes []string) string {
	for i, path := range volumes {
		if err := recycleFile(path); err != nil {
			if i > 0 {
				return "Only some parts went to the Recycle Bin: " + err.Error()
			}
			return "The archive was kept: " + err.Error()
		}
	}
	return ""
}
