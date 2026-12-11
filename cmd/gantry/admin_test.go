package main

import (
	"bufio"
	"strings"
	"testing"
)

func scripted(lines string, passwords ...string) (prompter, *strings.Builder) {
	out := &strings.Builder{}
	return prompter{
		in:  bufio.NewReader(strings.NewReader(lines)),
		out: out,
		readPassword: func() (string, error) {
			pw := passwords[0]
			passwords = passwords[1:]
			return pw, nil
		},
	}, out
}

func TestAtATerminalItAsksUntilEachAnswerWorks(t *testing.T) {
	p, out := scripted("\nAda Lovelace\nnot-an-email\nada@example.com\nParcel Co\n", "weak", "Str0ng!Pass", "Str0ng!Pass")
	a, pw, err := firstAdmin(adminInput{}, false, true, p)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "Ada Lovelace" || a.Email != "ada@example.com" || a.Organization != "Parcel Co" || pw != "Str0ng!Pass" {
		t.Fatalf("%+v %q", a, pw)
	}
	for _, said := range []string{"admin.email must be an email address", "the password needs at least 8 characters"} {
		if !strings.Contains(out.String(), said) {
			t.Fatalf("didn't say %q:\n%s", said, out)
		}
	}
}

func TestWithEmailAnEmptyPasswordMeansALink(t *testing.T) {
	p, _ := scripted("y\nAda Lovelace\nada@example.com\nParcel Co\n", "")
	a, pw, err := firstAdmin(adminInput{}, true, true, p)
	if err != nil || a == nil || pw != "" {
		t.Fatalf("%+v %q %v", a, pw, err)
	}
}

func TestPasswordsThatDontMatchAreAskedAgain(t *testing.T) {
	p, out := scripted("\nAda Lovelace\nada@example.com\nParcel Co\n", "Str0ng!Pass", "Str0ng!Typo", "Str0ng!Pass", "Str0ng!Pass")
	if _, pw, err := firstAdmin(adminInput{}, false, true, p); err != nil || pw != "Str0ng!Pass" {
		t.Fatal(pw, err)
	}
	if !strings.Contains(out.String(), "don't match") {
		t.Fatal(out)
	}
}

func TestSayingNoLeavesTheSignUpPage(t *testing.T) {
	p, _ := scripted("n\n")
	if a, _, err := firstAdmin(adminInput{}, false, true, p); a != nil || err != nil {
		t.Fatal(a, err)
	}
}

func TestWithoutATerminalOrFlagsNothingIsAsked(t *testing.T) {
	p, out := scripted("")
	if a, _, err := firstAdmin(adminInput{}, false, false, p); a != nil || err != nil || out.Len() != 0 {
		t.Fatal(a, err, out)
	}
	if a, _, err := firstAdmin(adminInput{skip: true}, false, true, p); a != nil || err != nil {
		t.Fatal(a, err)
	}
}

func TestFlagsWithThePasswordOnStdin(t *testing.T) {
	in := adminInput{name: "Ada Lovelace", email: "ada@example.com", organization: "Parcel Co", passwordStdin: true}
	p, _ := scripted("Str0ng!Pass\n")
	a, pw, err := firstAdmin(in, false, false, p)
	if err != nil || a == nil || pw != "Str0ng!Pass" {
		t.Fatal(a, pw, err)
	}
	p, _ = scripted("weak\n")
	if _, _, err := firstAdmin(in, false, false, p); err == nil {
		t.Fatal("a weak password was accepted")
	}
}

func TestFlagsWithoutAPasswordNeedEmail(t *testing.T) {
	in := adminInput{name: "Ada Lovelace", email: "ada@example.com", organization: "Parcel Co"}
	p, _ := scripted("")
	if _, _, err := firstAdmin(in, false, false, p); err == nil || !strings.Contains(err.Error(), "--admin-password-stdin") {
		t.Fatal(err)
	}
	if a, pw, err := firstAdmin(in, true, false, p); err != nil || a == nil || pw != "" {
		t.Fatal(a, pw, err)
	}
	if _, _, err := firstAdmin(adminInput{name: "Ada Lovelace"}, true, false, p); err == nil {
		t.Fatal("a partial first account was accepted")
	}
}
