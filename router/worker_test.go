package main

import (
	"errors"
	"log/slog"
	"slices"
	"testing"

	"samuelemusiani/sasso/internal"
	"samuelemusiani/sasso/router/fw"
)

var errFakeAdd = errors.New("fake add failure")

// fakeFirewall keeps the rules in memory. AddPortForwardRule fails for the
// rules in failAdd.
type fakeFirewall struct {
	rules   []fw.Rule
	added   []fw.Rule
	failAdd []fw.Rule
}

func (*fakeFirewall) ConstructPortForwardRule(outPort, destPort uint16, destIP string) fw.Rule {
	return fw.Rule{OutPort: outPort, DestPort: destPort, DestIP: destIP}
}

func (f *fakeFirewall) PortForwardRules() ([]fw.Rule, error) {
	return slices.Clone(f.rules), nil
}

func (f *fakeFirewall) AddPortForwardRule(r fw.Rule) error {
	if slices.Contains(f.failAdd, r) {
		return errFakeAdd
	}

	f.rules = append(f.rules, r)
	f.added = append(f.added, r)

	return nil
}

func (f *fakeFirewall) AddPortForwardRules(rules []fw.Rule) error {
	for _, r := range rules {
		if err := f.AddPortForwardRule(r); err != nil {
			return err
		}
	}

	return nil
}

func (f *fakeFirewall) RemovePortForwardRule(r fw.Rule) error {
	f.rules = slices.DeleteFunc(f.rules, func(c fw.Rule) bool { return c == r })

	return nil
}

func (f *fakeFirewall) RemovePortForwardRules(rules []fw.Rule) error {
	for _, r := range rules {
		_ = f.RemovePortForwardRule(r)
	}

	return nil
}

func (*fakeFirewall) VerifyPortForwardRule(_ fw.Rule) (bool, error) {
	return true, nil
}

func (*fakeFirewall) VerifyPortForwardRules(_ []fw.Rule) ([]fw.Rule, error) {
	return nil, nil
}

func pf(id uint, outPort, destPort uint16, destIP string) internal.PortForward {
	return internal.PortForward{ID: id, OutPort: outPort, DestPort: destPort, DestIP: destIP}
}

func rule(p internal.PortForward) fw.Rule {
	return fw.Rule{OutPort: p.OutPort, DestPort: p.DestPort, DestIP: p.DestIP}
}

func TestApplyPortForwardsSkipsInvalidDestIP(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	f := &fakeFirewall{rules: nil, added: nil, failAdd: nil}

	valid1 := pf(1, 20001, 22, "10.254.0.2")
	valid2 := pf(4, 20004, 80, "10.254.0.3")
	wanted := []internal.PortForward{
		valid1,
		pf(2, 20002, 22, "10.254.0.010"),
		pf(3, 20003, 22, " 10.254.0.2"),
		valid2,
		pf(5, 20005, 22, "10.254.0.2-4"),
		pf(6, 20006, 22, "::ffff:10.254.0.2"),
		pf(7, 20007, 22, ""),
	}

	err := applyPortForwardsToFirewall(logger, f, wanted)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []fw.Rule{rule(valid1), rule(valid2)}
	if !slices.Equal(f.added, want) {
		t.Errorf("added rules %v, want %v", f.added, want)
	}
}

func TestApplyPortForwardsContinuesAfterFailedAdd(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)

	first := pf(1, 20001, 22, "10.254.0.2")
	failing := pf(2, 20002, 22, "10.254.0.3")
	last := pf(3, 20003, 22, "10.254.0.4")
	f := &fakeFirewall{rules: nil, added: nil, failAdd: []fw.Rule{rule(failing)}}

	err := applyPortForwardsToFirewall(logger, f, []internal.PortForward{first, failing, last})
	if !errors.Is(err, errFakeAdd) {
		t.Errorf("error %v, want one wrapping %v", err, errFakeAdd)
	}

	want := []fw.Rule{rule(first), rule(last)}
	if !slices.Equal(f.added, want) {
		t.Errorf("added rules %v, want %v", f.added, want)
	}
}
