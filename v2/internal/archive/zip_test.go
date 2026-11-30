package archive

import (
	"archive/tar"
	"bytes"
	"compress/flate"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/smarty/assertions/should"
	"github.com/smarty/gunit"
	"github.com/smarty/satisfy/v2/internal/model"
)

func TestZipArchiveFixture(t *testing.T) {
	gunit.Run(new(ZipArchiveFixture), t)
}

type ZipArchiveFixture struct {
	*gunit.Fixture
	buffer *bytes.Buffer
}

func (this *ZipArchiveFixture) Setup() {
	this.buffer = bytes.NewBuffer(nil)
}

func (this *ZipArchiveFixture) TestWrittenArchiveCanBeReadBack() {
	this.writeArchive(flate.BestCompression)
	reader := this.openReader(bytes.NewReader(this.buffer.Bytes()))
	defer func() { _ = reader.Close() }()

	for _, entry := range zipFixtureEntries {
		header, err := reader.Next()
		this.So(err, should.BeNil)
		if err != nil {
			return
		}
		this.So(header.Name, should.Equal, entry.name)
		this.So(header.Size, should.Equal, int64(len(entry.contents)))
		this.So(header.Typeflag, should.Equal, byte(0))
		this.So(header.Mode, should.Equal, int64(0644))
		this.So(header.ModTime.Unix(), should.Equal, zipFixtureModTime.Unix())

		contents, err := io.ReadAll(reader)
		this.So(err, should.BeNil)
		this.So(string(contents), should.Equal, string(entry.contents))
	}

	_, err := reader.Next()
	this.So(err, should.Equal, io.EOF)
}

func (this *ZipArchiveFixture) TestCloseRemovesTemporaryArchiveFile() {
	this.writeArchive(flate.DefaultCompression)
	reader := this.openReader(bytes.NewReader(this.buffer.Bytes()))
	tempName := reader.file.Name()

	_, statErr := os.Stat(tempName)
	this.So(statErr, should.BeNil)

	this.So(reader.Close(), should.BeNil)

	_, statErr = os.Stat(tempName)
	this.So(os.IsNotExist(statErr), should.BeTrue)
}

func (this *ZipArchiveFixture) TestEmptyArchiveYieldsEOF() {
	writer := NewZipArchiveWriter(this.buffer, flate.DefaultCompression)
	this.So(writer.Close(), should.BeNil)

	reader := this.openReader(bytes.NewReader(this.buffer.Bytes()))
	defer func() { _ = reader.Close() }()

	_, err := reader.Next()
	this.So(err, should.Equal, io.EOF)
}

func (this *ZipArchiveFixture) TestMalformedArchiveReportsErrorFromNext() {
	reader := this.openReader(strings.NewReader("this is not a zip archive"))
	defer func() { _ = reader.Close() }()

	_, err := reader.Next()
	this.So(err, should.NotBeNil)
	this.So(err, should.NotEqual, io.EOF)
}

func (this *ZipArchiveFixture) TestConfiguredCompressionLevelIsApplied() {
	uncompressed := this.archiveSizeAtLevel(flate.NoCompression)
	compressed := this.archiveSizeAtLevel(flate.BestCompression)
	this.So(compressed, should.BeLessThan, uncompressed)
}

// UploadApp closes the compressor after DirectoryPackageBuilder.Build has already
// closed the archive writer; for zip these are the same object.
func (this *ZipArchiveFixture) TestWriterCloseIsIdempotent() {
	writer := NewZipArchiveWriter(this.buffer, flate.DefaultCompression)
	writer.WriteHeader(model.ArchiveHeader{
		Name:    "file.txt",
		Size:    int64(len("contents")),
		ModTime: zipFixtureModTime,
	})
	_, _ = writer.Write([]byte("contents"))

	this.So(writer.Close(), should.BeNil)
	this.So(writer.Close(), should.BeNil)

	reader := this.openReader(bytes.NewReader(this.buffer.Bytes()))
	defer func() { _ = reader.Close() }()

	header, err := reader.Next()
	this.So(err, should.BeNil)
	if err != nil {
		return
	}
	this.So(header.Name, should.Equal, "file.txt")
	contents, _ := io.ReadAll(reader)
	this.So(string(contents), should.Equal, "contents")
}

func (this *ZipArchiveFixture) TestReadAtServesTheDownloadedArchive() {
	this.writeArchive(flate.DefaultCompression)
	reader := this.openReader(bytes.NewReader(this.buffer.Bytes()))
	defer func() { _ = reader.Close() }()

	signature := make([]byte, 4)
	n, err := reader.ReadAt(signature, 0)
	this.So(n, should.Equal, 4)
	this.So(err, should.BeNil)
	this.So(signature, should.Resemble, []byte("PK\x03\x04"))
}

func (this *ZipArchiveFixture) TestSymlinksAndExecutablesSurviveTheRoundTrip() {
	writer := NewZipArchiveWriter(this.buffer, flate.DefaultCompression)
	this.So(writer.WriteHeader(model.ArchiveHeader{Name: "bin/tool", Size: 4, ModTime: zipFixtureModTime, Executable: true}), should.BeNil)
	_, _ = writer.Write([]byte("tool"))
	this.So(writer.WriteHeader(model.ArchiveHeader{Name: "bin/link", Size: 4, ModTime: zipFixtureModTime, LinkName: "tool"}), should.BeNil)
	this.So(writer.Close(), should.BeNil)

	reader := this.openReader(bytes.NewReader(this.buffer.Bytes()))
	defer func() { _ = reader.Close() }()

	executable, err := reader.Next()
	this.So(err, should.BeNil)
	this.So(executable.Typeflag, should.Equal, byte(0)) // a regular file, as for other zip entries
	this.So(executable.Mode, should.Equal, int64(0755))
	contents, _ := io.ReadAll(reader)
	this.So(string(contents), should.Equal, "tool")

	link, err := reader.Next()
	this.So(err, should.BeNil)
	this.So(link.Typeflag, should.Equal, byte(tar.TypeSymlink))
	this.So(link.Linkname, should.Equal, "tool")
	this.So(link.Size, should.Equal, int64(0))
}

func (this *ZipArchiveFixture) writeArchive(level int) {
	writer := NewZipArchiveWriter(this.buffer, level)
	for _, entry := range zipFixtureEntries {
		writer.WriteHeader(model.ArchiveHeader{
			Name:    entry.name,
			Size:    int64(len(entry.contents)),
			ModTime: zipFixtureModTime,
		})
		_, err := writer.Write(entry.contents)
		this.So(err, should.BeNil)
	}
	this.So(writer.Close(), should.BeNil)
}

func (this *ZipArchiveFixture) archiveSizeAtLevel(level int) int {
	buffer := bytes.NewBuffer(nil)
	writer := NewZipArchiveWriter(buffer, level)
	payload := bytes.Repeat([]byte("compressible content "), 1024)
	writer.WriteHeader(model.ArchiveHeader{
		Name:    "payload.txt",
		Size:    int64(len(payload)),
		ModTime: zipFixtureModTime,
	})
	_, _ = writer.Write(payload)
	_ = writer.Close()
	return buffer.Len()
}

var zipFixtureModTime = time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

var zipFixtureEntries = []struct {
	name     string
	contents []byte
}{
	{name: "greeting.txt", contents: []byte("Hello, Zip!")},
	{name: "empty.txt", contents: nil},
	{name: "nested/path/data.bin", contents: buildBinaryPayload()},
}

func buildBinaryPayload() []byte {
	payload := make([]byte, 64*1024)
	for i := range payload {
		payload[i] = byte(i * 7 % 253)
	}
	return payload
}

func (this *ZipArchiveFixture) openReader(source io.Reader) *ZipArchiveReader {
	reader, err := NewZipArchiveReader(source, 0, nil)
	this.So(err, should.BeNil)
	return reader.(*ZipArchiveReader)
}

func (this *ZipArchiveFixture) TestDownloadFailureIsReturnedAsError() {
	failure := errors.New("connection reset")
	reader, err := NewZipArchiveReader(iotest.ErrReader(failure), 0, nil)
	this.So(reader, should.BeNil)
	this.So(errors.Is(err, failure), should.BeTrue)
}

func (this *ZipArchiveFixture) TestDownloadFailureStopsProgressReports() {
	var reports []model.Progress
	var lock sync.Mutex
	_, err := NewZipArchiveReader(iotest.ErrReader(errors.New("connection reset")), 0, func(progress model.Progress) {
		lock.Lock()
		defer lock.Unlock()
		reports = append(reports, progress)
	})
	this.So(err, should.NotBeNil)

	lock.Lock()
	defer lock.Unlock()
	this.So(reports, should.NotBeEmpty)
	if len(reports) > 0 {
		this.So(reports[len(reports)-1].Done, should.BeTrue) // Close ran, so no reports follow
	}
}

func (this *ZipArchiveFixture) TestDownloadProgressReportsTheExpectedSize() {
	this.writeArchive(flate.BestCompression)
	size := int64(this.buffer.Len())
	var reports []model.Progress
	var lock sync.Mutex

	reader, err := NewZipArchiveReader(bytes.NewReader(this.buffer.Bytes()), size, func(progress model.Progress) {
		lock.Lock()
		defer lock.Unlock()
		reports = append(reports, progress)
	})
	this.So(err, should.BeNil)
	defer func() { _ = reader.Close() }()

	lock.Lock()
	defer lock.Unlock()
	this.So(reports, should.NotBeEmpty)
	if len(reports) > 0 {
		last := reports[len(reports)-1]
		this.So(last.Total, should.Equal, size)
		this.So(last.Written, should.Equal, size)
	}
}

func (this *ZipArchiveFixture) TestReadBeforeNextReturnsEOF() {
	this.writeArchive(flate.BestCompression)
	reader := this.openReader(bytes.NewReader(this.buffer.Bytes()))
	defer func() { _ = reader.Close() }()

	n, err := reader.Read(make([]byte, 8))

	this.So(n, should.Equal, 0)
	this.So(err, should.Equal, io.EOF)
}
