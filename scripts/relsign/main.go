// Command relsign manages release signatures (see internal/relsign). Run it from the repository root:
//
//	go run ./scripts/relsign keygen <private key file>   new key pair; the public half is added to release_keys.pub
//	go run ./scripts/relsign sign <file> <signature>     sign with $RELEASE_SIGNING_KEY (goreleaser runs this)
//	go run ./scripts/relsign verify <file> <signature>
//	go run ./scripts/relsign enabled                     exit 0 when release_keys.pub lists a key
package main

import (
	"errors"
	"fmt"
	"os"

	"manydb/internal/relsign"
)

const keysFile = "internal/relsign/release_keys.pub"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "relsign:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	keys, err := relsign.Keys()
	if err != nil {
		return err
	}
	switch {
	case len(args) == 1 && args[0] == "enabled":
		if len(keys) == 0 {
			return errors.New("release_keys.pub lists no key")
		}
		return nil
	case len(args) == 2 && args[0] == "keygen":
		return keygen(args[1])
	case len(args) == 3 && args[0] == "sign":
		msg, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		key := os.Getenv("RELEASE_SIGNING_KEY")
		if key == "" {
			return errors.New("RELEASE_SIGNING_KEY is not set")
		}
		sig, err := relsign.Sign(key, keys, msg)
		if err != nil {
			return err
		}
		return os.WriteFile(args[2], []byte(sig+"\n"), 0o644)
	case len(args) == 3 && args[0] == "verify":
		msg, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		sig, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		return relsign.Verify(keys, msg, sig)
	}
	return errors.New("usage: relsign keygen <private key file> | sign <file> <signature> | verify <file> <signature> | enabled")
}

func keygen(path string) error {
	pub, priv, err := relsign.Generate()
	if err != nil {
		return err
	}
	pf, err := os.OpenFile(keysFile, os.O_APPEND|os.O_WRONLY, 0) // first: it fails outside the repository root
	if err != nil {
		return err
	}
	defer pf.Close()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // never over an existing key
	if err != nil {
		return err
	}
	if _, err := f.WriteString(priv + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if _, err := pf.WriteString(pub + "\n"); err != nil {
		return err
	}
	fmt.Printf("private key: %s (back it up, never commit it)\npublic key added to %s\n", path, keysFile)
	return nil
}
