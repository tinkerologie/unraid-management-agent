package collectors

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/digitalocean/go-libvirt"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/resourceicon"
)

func TestVMCollectorResolvesIconFromDomainXML(t *testing.T) {
	builtin := t.TempDir()
	icon := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRvm")
	for _, name := range []string{"fedora.png", "windows.png", "default.png"} {
		if err := os.WriteFile(filepath.Join(builtin, name), icon, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	disk := `<devices><disk device='disk'><source file='/vm/disk.img'/></disk></devices>`
	tests := []struct {
		name, description string
		xmlErr            error
		wantPath          string
	}{
		{"template icon", `<domain><metadata><vmtemplate xmlns="http://unraid" name="Fedora" icon="fedora.png" os="fedora"/></metadata>` + disk + `</domain>`, nil, "fedora.png"},
		{"localtime clock infers windows", `<domain><clock offset='localtime'/>` + disk + `</domain>`, nil, "windows.png"},
		{"default icon suppressed", `<domain><metadata><vmtemplate xmlns="unraid" icon="default.png"/></metadata></domain>`, nil, ""},
		{"XML failure clears icon", "", errors.New("libvirt unavailable"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dom := libvirt.Domain{Name: "guest"}
			fake := &fakeLibvirtVM{t: t, requestedDomain: dom, description: tt.description, xmlErr: tt.xmlErr}
			c := NewVMCollector(&domain.Context{})
			c.icons = resourceicon.New(resourceicon.Roots{VMBuiltin: builtin})
			vm := &dto.VMInfo{ResourceIcon: dto.ResourceIcon{IconURL: "https://stale.example/icon.png"}}
			c.getDomainXMLInfo(fake, dom, vm)
			want := dto.ResourceIcon{}
			if tt.wantPath != "" {
				want = dto.ResourceIcon{HasLocalIcon: true, IconHash: vm.IconHash, LocalIconPath: filepath.Join(builtin, tt.wantPath)}
				if len(vm.IconHash) != 16 {
					t.Errorf("IconHash = %q", vm.IconHash)
				}
			}
			if vm.ResourceIcon != want {
				t.Errorf("icon = %+v, want %+v", vm.ResourceIcon, want)
			}
			if fake.xmlCalls != 1 {
				t.Errorf("domain XML fetched %d times, want once", fake.xmlCalls)
			}
		})
	}
}
