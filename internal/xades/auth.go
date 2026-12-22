package xades

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alapierre/go-ksef-client/ksef"
	"github.com/alapierre/go-ksef-client/ksef/api"
	"github.com/alapierre/go-ksef-client/ksef/tpl"
	"golang.org/x/term"
)

type Certificate struct {
	Cert string `short:"c" required:"" type:"existingfile" help:"KSeF Authentication certificate in PEM format"`
	Key  string `short:"k" required:"" type:"existingfile" help:"Encrypted PKCS#8 PEM private key (password from terminal or KSEF_KEY_PASSWORD)"`
}

func ValidateNIP(nip string) error {
	if len(nip) != 10 {
		return fmt.Errorf("--identifier must be a ten-digit NIP")
	}
	for _, digit := range nip {
		if digit < '0' || digit > '9' {
			return fmt.Errorf("--identifier must be a ten-digit NIP")
		}
	}
	return nil
}

type Signer struct {
	args     []string
	password string
}

func Card(module string, slot int) Signer {
	return Signer{args: []string{"card", "-d", module, "-s", strconv.Itoa(slot)}}
}

func (c Certificate) Signer() (Signer, error) {
	password := os.Getenv("KSEF_KEY_PASSWORD")
	if password == "" {
		fd := int(os.Stdin.Fd())
		if !term.IsTerminal(fd) {
			return Signer{}, fmt.Errorf("set KSEF_KEY_PASSWORD or run in a terminal to enter the private key password")
		}
		fmt.Fprint(os.Stderr, "Private key password: ")
		value, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return Signer{}, fmt.Errorf("read private key password: %w", err)
		}
		if len(value) == 0 {
			return Signer{}, fmt.Errorf("private key password cannot be empty")
		}
		password = string(value)
		clear(value)
	}
	return Signer{args: []string{"keystore", "-c", c.Cert, "-k", c.Key}, password: password}, nil
}

func (s Signer) Authenticate(ctx context.Context, auth *ksef.AuthFacade) (*api.AuthenticationTokensResponse, error) {
	nip, ok := ksef.NipFromContext(ctx)
	if !ok {
		return nil, ksef.ErrNoNip
	}
	helper, err := exec.LookPath("godss")
	if err != nil {
		return nil, fmt.Errorf("XAdES signing requires godss on PATH: %w", err)
	}
	challenge, err := auth.GetChallenge(ctx)
	if err != nil {
		return nil, err
	}
	request, err := tpl.RenderAuthRequestXML(tpl.AuthRequestData{
		Challenge: string(challenge.Challenge), Identifier: nip,
		SubjectIdentifierType: "certificateSubject",
	})
	if err != nil {
		return nil, err
	}
	signed, err := s.signWithGodss(ctx, helper, request)
	if err != nil {
		return nil, err
	}
	init, err := auth.AuthWithXades(ctx, signed)
	if err != nil {
		return nil, err
	}
	pollCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tokens, err := auth.AuthWaitAndRedeem(pollCtx, init, time.Second)
	if err != nil {
		// SDK v1.1.0 exposes terminal authentication statuses only as plain text.
		// Match its single-line 415 error before adding command-specific guidance.
		message := err.Error()
		if strings.HasPrefix(message, "uwierzytelnianie zakończone kodem 415 (") && !strings.Contains(message, "\n") {
			return nil, fmt.Errorf("authentication reference %s: %w\nSprawdź, czy na wybranym środowisku KSeF osoba podpisująca ma uprawnienia do działania w imieniu firmy o NIP-ie podanym w -i.", init.ReferenceNumber, err)
		}
		return nil, fmt.Errorf("authentication reference %s: %w", init.ReferenceNumber, err)
	}
	return tokens, nil
}

func (s Signer) signWithGodss(ctx context.Context, helper string, request []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "ksef-xades-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	input := filepath.Join(dir, "auth.xml")
	if err := os.WriteFile(input, request, 0600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, helper, append(s.args, input)...)
	if s.password != "" {
		cmd.Env = append(cmd.Environ(), "SIG_PIN="+s.password)
	}
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("godss %s signing failed: %w", s.args[0], err)
	}
	return os.ReadFile(filepath.Join(dir, "auth.signed.xml"))
}
