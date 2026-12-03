package repositorytests

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"strings"
)

// This file keeps the whole-document JUnit parser that the runner used
// before issue 961, unchanged except for its names, as the reference the
// streaming parser must match on every report that parsed before.

type referenceCase struct {
	Name      string    `xml:"name,attr"`
	Classname string    `xml:"classname,attr"`
	Failure   *struct{} `xml:"failure"`
	Error     *struct{} `xml:"error"`
	Skipped   *struct{} `xml:"skipped"`
}

type referenceSuite struct {
	Name   string           `xml:"name,attr"`
	Cases  []referenceCase  `xml:"testcase"`
	Suites []referenceSuite `xml:"testsuite"`
}

// parseJUnitReference is the former parseJUnitBytes: it neutralizes the
// whole report, decodes it into a tree, then walks the tree.
func parseJUnitReference(raw []byte, failing func(classname, name string)) (map[string]string, error) {
	raw, replaced := neutralizeIllegal(raw)
	illegalName := func(names ...string) bool {
		if !replaced {
			return false
		}
		for _, name := range names {
			if strings.Contains(name, illegalPlaceholder) {
				return true
			}
		}
		return false
	}
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	decoder.Strict = true
	decoder.Entity = map[string]string{}
	var root struct {
		XMLName xml.Name
		referenceSuite
	}
	if err := decoder.Decode(&root); err != nil || (root.XMLName.Local != "testsuites" && root.XMLName.Local != "testsuite") {
		return nil, refuse(RunnerFailureReportParse)
	}
	out := map[string]string{}
	rank := map[string]int{Pass: 0, Skip: 1, Fail: 2}
	cases := 0
	var walk func(referenceSuite, [32]byte, int) error
	walk = func(s referenceSuite, parent [32]byte, depth int) error {
		switch {
		case depth > MaxSuiteDepth:
			return refuse(RunnerFailureReportTooDeep)
		case len(s.Name) > MaxNameBytes:
			return refuse(RunnerFailureReportNameTooLong)
		case illegalName(s.Name):
			return refuse(RunnerFailureReportNameIllegal)
		}
		// A fixed-size digest per level keeps memory constant in depth.
		scope := sha256.Sum256(append(append(parent[:], framed(s.Name)...), 's'))
		for _, c := range s.Cases {
			cases++
			switch {
			case cases > MaxTests:
				return refuse(RunnerFailureReportTooManyTests)
			case len(c.Name) > MaxNameBytes || len(c.Classname) > MaxNameBytes:
				return refuse(RunnerFailureReportNameTooLong)
			case illegalName(c.Name, c.Classname):
				return refuse(RunnerFailureReportNameIllegal)
			}
			status := Pass
			if c.Failure != nil || c.Error != nil {
				status = Fail
				if failing != nil {
					failing(c.Classname, c.Name)
				}
			} else if c.Skipped != nil {
				status = Skip
			}
			sum := sha256.Sum256(append(append(append(scope[:0:0], scope[:]...), framed(c.Classname)...), framed(c.Name)...))
			key := hex.EncodeToString(sum[:])
			if previous, ok := out[key]; !ok || rank[status] > rank[previous] {
				out[key] = status
			}
		}
		for _, child := range s.Suites {
			if err := walk(child, scope, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root.referenceSuite, [32]byte{}, 0); err != nil {
		return nil, err
	}
	return out, nil
}
