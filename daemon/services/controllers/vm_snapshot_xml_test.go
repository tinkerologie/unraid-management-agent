package controllers

import (
	"encoding/xml"
	"testing"
)

func TestSnapshotXMLEscapesNameAndDescription(t *testing.T) {
	name := "snap</name><memory file='/boot/x'/><name>"
	desc := "x</description><memory file='/boot/y'/><description>"

	var doc struct {
		XMLName     xml.Name   `xml:"domainsnapshot"`
		Name        string     `xml:"name"`
		Description string     `xml:"description"`
		Memory      []struct{} `xml:"memory"`
	}
	if err := xml.Unmarshal([]byte(snapshotXML(name, desc)), &doc); err != nil {
		t.Fatalf("snapshot XML does not parse: %v", err)
	}
	if doc.Name != name || doc.Description != desc || len(doc.Memory) != 0 {
		t.Errorf("caller text changed the XML structure: name=%q description=%q memory elements=%d",
			doc.Name, doc.Description, len(doc.Memory))
	}
}

func TestSnapshotXMLOmitsEmptyDescription(t *testing.T) {
	if got, want := snapshotXML("snap1", ""), "<domainsnapshot><name>snap1</name></domainsnapshot>"; got != want {
		t.Errorf("snapshotXML = %q, want %q", got, want)
	}
}
