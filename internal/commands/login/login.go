package login

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"go-ksef-cli/internal/app"
	"go-ksef-cli/internal/config"
	"go-ksef-cli/internal/xades"

	"github.com/alapierre/go-ksef-client/ksef"
	"github.com/alapierre/go-ksef-client/ksef/api"
	"github.com/sirupsen/logrus"
)

var logger = logrus.WithField("component", "command login")

type Cmd struct {
	Token TokenCmd `cmd:"" default:"withargs" help:"Log in with a KSeF authorisation token (default)"`
	Cert  CertCmd  `cmd:"" help:"Log in with a KSeF Authentication certificate using godss. Use --no-store to test it."`
}

type TokenCmd struct {
	SessionOptions
	EncryptedTokenFile string `type:"existingfile" help:"Authenticate with a keystore-encrypted token file (takes precedence over --token and KSEF_TOKEN)"`
	Identifier         string `short:"i" help:"context identifier (NIP)"`
	Token              string `short:"t" env:"KSEF_TOKEN" optional:"" help:"KSeF authorisation token, if not provided it will be loaded from keystore (it should be stored first)"`
}

type CertCmd struct {
	SessionOptions
	Identifier string `short:"i" required:"" help:"KSeF context NIP"`
	xades.Certificate
}

type SessionOptions struct {
	PrintSessionToken bool `short:"p" env:"KSEF_PRINT_SESSION_TOKEN" help:"print session token"`
	Raw               bool `short:"r" env:"KSEF_RAW" help:"print only raw access token to stdout without formatting"`
	NoStore           bool `short:"n" help:"do not store session token"`
}

func (c *SessionOptions) start(identifier, env string) {
	logger.Infof("Trying to login into KSeF, identifier: %s, env: %s", identifier, env)
	if !c.Raw {
		fmt.Printf("Trying to login into KSeF, identifier: %s, env: %s\n", identifier, env)
	}
}

func (c *TokenCmd) Run(cfg *config.Config) error {
	c.start(c.Identifier, cfg.Env)
	mode := app.SessionPersistDisabled
	var token string
	var err error
	if c.EncryptedTokenFile != "" {
		mode = app.SessionIsolated
		token, err = app.ReadEncryptedAuthTokenFile(c.EncryptedTokenFile, cfg.Env, c.Identifier)
	} else {
		token, err = app.ResolveAuthToken(c.Token, cfg.Env, c.Identifier)
	}
	if err != nil {
		return err
	}

	appContext, err := app.New(token, cfg.Env, c.Identifier, app.WithSessionPersistence(mode))
	if err != nil {
		return err
	}
	ctx := ksef.ContextWithEnv(context.Background(), c.Identifier, appContext.Env)
	ksefToken, err := ksef.WithKsefToken(ctx, appContext.AuthFacade, appContext.Encryptor, token)
	if err != nil {
		return err
	}

	return c.finish(ksefToken, appContext.Env.Name(), c.Identifier)
}

func (c *CertCmd) Validate() error {
	return xades.ValidateNIP(c.Identifier)
}

func (c *CertCmd) Run(cfg *config.Config) error {
	var env ksef.Environment
	if err := env.UnmarshalText([]byte(cfg.Env)); err != nil {
		return err
	}
	c.start(c.Identifier, cfg.Env)
	signer, err := c.Signer()
	if err != nil {
		return err
	}
	ctx := ksef.ContextWithEnv(context.Background(), c.Identifier, env)
	auth, err := ksef.NewAuthFacade(env, &http.Client{Timeout: 30 * time.Second})
	if err != nil {
		return err
	}
	tokens, err := signer.Authenticate(ctx, auth)
	if err != nil {
		return fmt.Errorf("certificate login: %w", err)
	}

	// A test session is disposable unless the caller requested its tokens.
	if c.NoStore && !c.Raw && !c.PrintSessionToken {
		if err := auth.CloseAuthSession(ctx, tokens.AccessToken.Token); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not close the test session: %v\n", err)
		}
	}
	return c.finish(tokens, env.Name(), c.Identifier)
}

func (c *SessionOptions) finish(ksefToken *api.AuthenticationTokensResponse, env, nip string) error {
	if !c.NoStore {
		if err := app.StoreSessionTokenWithError(ksefToken, env, nip); err != nil {
			return err
		}
	}

	if c.Raw {
		fmt.Println(ksefToken.AccessToken.Token)
	} else if c.PrintSessionToken {
		app.PrintTokens(ksefToken)
	} else {
		fmt.Printf("login successful\n")
		logger.Info("login successful")
	}

	return nil
}
