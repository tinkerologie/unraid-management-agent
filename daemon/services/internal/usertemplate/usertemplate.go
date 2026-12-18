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
	if read == nil {
		read = func(path string, _ fs.DirEntry) (Template, error) { return Read(path) }
	}
	var found Template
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
		matched, found = true, template
		return nil
	})
	if err != nil || !matched {
		return Template{}, false
	}
	return found, true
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
