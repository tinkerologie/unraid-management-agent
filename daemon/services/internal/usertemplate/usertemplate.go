// Package usertemplate finds Docker Manager's native user templates by
// container name. Templates are untrusted files on the flash drive, so reads
// are bounded, symlinks are rejected and only plain XML is decoded.
package usertemplate

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	maxEntries = 1024
	maxBytes   = 1 << 20
)

var errInvalid = errors.New("invalid native user template")

// Template is the part of a native user template its readers use.
type Template struct {
	XMLName xml.Name `xml:"Container"`
	Names   []struct {
		XMLName xml.Name
		Text    string `xml:",chardata"`
	} `xml:"Name"`
	TemplateURLs []string `xml:"TemplateURL"`
	Icons        []string `xml:"Icon"`
	WebUIs       []string `xml:"WebUI"`
	Supports     []string `xml:"Support"`
	Projects     []string `xml:"Project"`
	Registries   []string `xml:"Registry"`
	Shells       []string `xml:"Shell"`
}

// Entry binds a decoded native user template to its on-disk file path.
type Entry struct {
	Path     string
	Template Template
}

// SingleName returns the template's sole unnamespaced non-empty Name element.
func (t Template) SingleName() (string, bool) {
	if len(t.Names) != 1 || t.Names[0].XMLName.Space != "" || t.Names[0].Text == "" {
		return "", false
	}
	return t.Names[0].Text, true
}

// Named reports whether the template has one unnamespaced Name equal to name.
func (t Template) Named(name string) bool {
	return len(t.Names) == 1 && t.Names[0].XMLName.Space == "" && t.Names[0].Text == name
}

// ReadFunc reads the template file at path, found as entry during the walk.
type ReadFunc func(path string, entry fs.DirEntry) (Template, error)

// Find returns the one template below dir named name. Hidden files and
// directories are skipped, unreadable templates are ignored, and a missing
// directory, an oversized tree or more than one match finds nothing. A nil
// read uses Read.
func Find(ctx context.Context, dir, name string, read ReadFunc) (Template, bool) {
	entry, ok := FindWithPath(ctx, dir, name, read)
	if !ok {
		return Template{}, false
	}
	return entry.Template, true
}

// FindWithPath returns the sole template below dir named name along with its
// matched file path. It enforces the same traversal, safety, and ambiguity
// limits as Find.
func FindWithPath(ctx context.Context, dir, name string, read ReadFunc) (Entry, bool) {
	if read == nil {
		read = defaultRead
	}
	var found Entry
	matched := false
	entries := 0
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		entries++
		if err != nil || ctx.Err() != nil || entries > maxEntries {
			return fs.ErrInvalid
		}
		if path != dir && strings.HasPrefix(entry.Name(), ".") && entry.IsDir() {
			return fs.SkipDir
		}
		if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".xml" || strings.HasPrefix(entry.Name(), ".") {
			return nil
		}
		template, err := read(path, entry)
		if err != nil || !template.Named(name) {
			return nil
		}
		if matched {
			return fs.ErrInvalid
		}
		matched = true
		found = Entry{Path: path, Template: template}
		return nil
	})
	if err != nil || !matched {
		return Entry{}, false
	}
	return found, true
}

// Index walks dir once and returns all unambiguously named native user
// templates keyed by container name. Duplicate container names are omitted
// without discarding other templates. A missing directory, cancelled context,
// or oversized tree returns nil. A nil read uses Read.
func Index(ctx context.Context, dir string, read ReadFunc) map[string]Entry {
	if dir == "" {
		return nil
	}
	if read == nil {
		read = defaultRead
	}
	index := make(map[string]Entry)
	ambiguous := make(map[string]bool)
	entries := 0
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		entries++
		if err != nil || ctx.Err() != nil || entries > maxEntries {
			return fs.ErrInvalid
		}
		if path != dir && strings.HasPrefix(entry.Name(), ".") && entry.IsDir() {
			return fs.SkipDir
		}
		if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".xml" || strings.HasPrefix(entry.Name(), ".") {
			return nil
		}
		template, err := read(path, entry)
		if err != nil {
			return nil
		}
		name, ok := template.SingleName()
		if !ok || ambiguous[name] {
			return nil
		}
		if _, exists := index[name]; exists {
			delete(index, name)
			ambiguous[name] = true
			return nil
		}
		index[name] = Entry{Path: path, Template: template}
		return nil
	})
	if err != nil {
		return nil
	}
	return index
}

func defaultRead(path string, _ fs.DirEntry) (Template, error) {
	return Read(path)
}

// Read decodes the template at path. It rejects symlinks, files that are not
// regular, oversized or group- or world-writable, and decodes as Decode.
func Read(path string) (Template, error) {
	// #nosec G304 -- path is an entry of the fixed native templates directory.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return Template{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes || info.Mode().Perm()&0o022 != 0 {
		return Template{}, errInvalid
	}
	reader := &io.LimitedReader{R: file, N: maxBytes + 1}
	template, err := Decode(reader)
	if err != nil {
		return Template{}, err
	}
	if reader.N <= 0 {
		return Template{}, errInvalid
	}
	return template, nil
}

// Decode decodes one template, rejecting XML directives, namespaced or
// repeated root elements and text outside the root.
func Decode(reader io.Reader) (Template, error) {
	var template Template
	err := decodeInto(reader, &template)
	return template, err
}

func decodeInto(reader io.Reader, template *Template) error {
	decoder := xml.NewDecoder(reader)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.Directive:
			return errInvalid
		case xml.StartElement:
			if template.XMLName.Local != "" || value.Name.Space != "" {
				return errInvalid
			}
			if err := decoder.DecodeElement(template, &value); err != nil {
				return err
			}
		case xml.CharData:
			if strings.TrimSpace(string(value)) != "" {
				return errInvalid
			}
		}
	}
}
