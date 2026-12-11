package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/fleetbase/gantry/internal/config"
)

// adminInput is the first account, from flags, standard input or questions at the terminal.
type adminInput struct {
	name, email, organization string
	passwordStdin, skip       bool
}

// prompter asks questions. readPassword reads without echoing; tests replace it.
type prompter struct {
	in           *bufio.Reader
	out          io.Writer
	readPassword func() (string, error)
}

func terminalPrompter() prompter {
	return prompter{
		in:  bufio.NewReader(os.Stdin),
		out: os.Stdout,
		readPassword: func() (string, error) {
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Println()
			return string(b), err
		},
	}
}

func isTerminal() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

func (p prompter) ask(question string) (string, error) {
	fmt.Fprint(p.out, question)
	line, err := p.in.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// askUntil asks again until check accepts the answer.
func (p prompter) askUntil(question string, check func(string) error) (string, error) {
	for {
		v, err := p.ask(question)
		if err != nil {
			return "", err
		}
		if err := check(v); err != nil {
			fmt.Fprintf(p.out, "  %v\n", err)
			continue
		}
		return v, nil
	}
}

// firstAdmin works out the first account and its password. From flags, it only checks them. At a
// terminal with no flags, it asks. Anywhere else it leaves the account out, and the first person to
// open Fleetbase signs up.
func firstAdmin(in adminInput, emailOn, interactive bool, p prompter) (*config.Admin, string, error) {
	if in.skip {
		return nil, "", nil
	}
	given := in.name != "" || in.email != "" || in.organization != ""
	if !given && !interactive {
		return nil, "", nil
	}
	if !given {
		fmt.Fprintln(p.out, "\nCreate the first account now, so nobody else can take the sign-up page. You'll sign in with it once the install is done.")
		yes, err := p.ask("Create it now? [Y/n] ")
		if err != nil {
			return nil, "", err
		}
		if strings.HasPrefix(strings.ToLower(yes), "n") {
			fmt.Fprintln(p.out, "  Then the first person to open Fleetbase signs up and becomes its administrator.")
			return nil, "", nil
		}
	}
	a := &config.Admin{Name: in.name, Email: in.email, Organization: in.organization}
	field := func(v *string, question string) error {
		if *v != "" {
			return nil
		}
		if !interactive {
			return errors.New("the first account needs --admin-name, --admin-email and --organization together")
		}
		got, err := p.askUntil(question, func(s string) error {
			probe := *a
			switch v {
			case &a.Name:
				probe.Name = s
			case &a.Email:
				probe.Email = s
			case &a.Organization:
				probe.Organization = s
			}
			return checkAdminField(probe, v == &a.Name, v == &a.Email)
		})
		*v = got
		return err
	}
	for _, f := range []struct {
		v *string
		q string
	}{{&a.Name, "Your full name: "}, {&a.Email, "Your email, to sign in with: "}, {&a.Organization, "Your organization's name: "}} {
		if err := field(f.v, f.q); err != nil {
			return nil, "", err
		}
	}
	if err := (config.Config{Admin: a}).ValidateAdmin(); err != nil {
		return nil, "", err
	}

	if in.passwordStdin {
		line, err := p.in.ReadString('\n')
		if err != nil && line == "" {
			return nil, "", errors.New("--admin-password-stdin needs the password on standard input")
		}
		pw := strings.TrimRight(line, "\r\n")
		if err := config.ValidAdminPassword(pw); err != nil {
			return nil, "", err
		}
		return a, pw, nil
	}
	if !interactive {
		if emailOn {
			return a, "", nil
		}
		return nil, "", errors.New("the first account needs a password: pass it with --admin-password-stdin, or set up email so it gets a link to set one")
	}
	hint := "Choose a password (at least 8 characters, with upper and lower case, a number and a symbol): "
	if emailOn {
		hint = "Choose a password, or press Enter to get an email with a link to set one: "
	}
	for {
		fmt.Fprint(p.out, hint)
		pw, err := p.readPassword()
		if err != nil {
			return nil, "", err
		}
		if pw == "" && emailOn {
			return a, "", nil
		}
		if err := config.ValidAdminPassword(pw); err != nil {
			fmt.Fprintf(p.out, "  %v\n", err)
			continue
		}
		fmt.Fprint(p.out, "Type it again: ")
		again, err := p.readPassword()
		if err != nil {
			return nil, "", err
		}
		if again != pw {
			fmt.Fprintln(p.out, "  The two don't match. Try again.")
			continue
		}
		return a, pw, nil
	}
}

// checkAdminField checks one answer as it's given, so a mistake is asked about straight away.
func checkAdminField(a config.Admin, name, email bool) error {
	if name {
		a.Email, a.Organization = "x@example.com", "Organization"
	} else if email {
		a.Name, a.Organization = "Name", "Organization"
	} else {
		a.Name, a.Email = "Name", "x@example.com"
	}
	return (config.Config{Admin: &a}).ValidateAdmin()
}
