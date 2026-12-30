// Package usertemplate finds Docker Manager's native user templates by
// container name. Templates are untrusted files on the flash drive, so reads
// are bounded, symlinks are rejected and only plain XML is decoded.
package usertemplate

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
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

var (
	errInvalid = errors.New("invalid native user template")
	// errUnreadable marks a walk that finished without some files' templates.
	errUnreadable = errors.New("unreadable native user template")
)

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
	entry, ok, err := FindWithPath(ctx, dir, name, read)
	if (err != nil && !errors.Is(err, errUnreadable)) || !ok || entry.Path == "" {
		return Template{}, false
	}
	return entry.Template, true
}

// FindWithPath returns the sole template below dir named name along with its
// matched file path. Several templates with that name return an empty Entry and
// true. It enforces the same traversal and safety limits as Find, and reports a
// missing directory, cancelled context, or oversized tree as an error. A file
// that cannot be read is also an error, but a match in another file is returned.
func FindWithPath(ctx context.Context, dir, name string, read ReadFunc) (Entry, bool, error) {
	var found Entry
	matched := false
	err := walkTemplates(ctx, dir, read, func(path string, template Template) error {
		if !template.Named(name) {
			return nil
		}
		if matched {
			found = Entry{}
			return nil
		}
		matched = true
		found = Entry{Path: path, Template: template}
		return nil
	})
	if err != nil && !errors.Is(err, errUnreadable) {
		return Entry{}, false, err
	}
	return found, matched, err
}

// Index walks dir once and returns all native user templates keyed by container
// name. Duplicate container names map to an empty Entry without discarding other
// templates. A missing directory, cancelled context, or oversized tree returns
// an error. A file that cannot be read is also an error, but the other templates
// are returned with it. A nil read uses Read.
func Index(ctx context.Context, dir string, read ReadFunc) (map[string]Entry, error) {
	index := make(map[string]Entry)
	err := walkTemplates(ctx, dir, read, func(path string, template Template) error {
		name, ok := template.SingleName()
		if !ok {
			return nil
		}
		if _, exists := index[name]; exists {
			index[name] = Entry{}
			return nil
		}
		index[name] = Entry{Path: path, Template: template}
		return nil
	})
	if err != nil && !errors.Is(err, errUnreadable) {
		return nil, err
	}
	return index, err
}

func walkTemplates(ctx context.Context, dir string, read ReadFunc, fn func(path string, template Template) error) error {
	if dir == "" {
		return fs.ErrInvalid
	}
	if read == nil {
		read = defaultRead
	}
	entries := 0
	var unreadable error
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
		if IsReadFailure(err) {
			unreadable = fmt.Errorf("%w: %w", errUnreadable, err)
		}
		if err != nil {
			return nil
		}
		return fn(path, template)
	})
	if err != nil {
		return err
	}
	return unreadable
}

// IsReadFailure reports whether a template could not be read, as opposed to
// being rejected, replaced by a symlink or deleted during the walk.
func IsReadFailure(err error) bool {
	var pathErr *fs.PathError
	return errors.As(err, &pathErr) && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ELOOP)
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
