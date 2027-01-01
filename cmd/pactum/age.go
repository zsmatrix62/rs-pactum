package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"

	"github.com/zsmatrix62/rs-pactum/internal/agecfg"
)

func runAge(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: pactum age <keygen|seal|decrypt|rewrap> [flags]")
		os.Exit(2)
	}
	switch args[0] {
	case "keygen":
		runAgeKeygen(args[1:])
	case "seal":
		runAgeSeal(args[1:])
	case "decrypt":
		runAgeDecrypt(args[1:])
	case "rewrap":
		runAgeRewrap(args[1:])
	default:
		fmt.Fprintln(os.Stderr, "unknown age command:", args[0])
		os.Exit(2)
	}
}

func runAgeKeygen(args []string) {
	fs := flag.NewFlagSet("age keygen", flag.ExitOnError)
	keyPath := fs.String("key", "", "private identity output path")
	pubPath := fs.String("pub", "", "public recipient output path")
	_ = fs.Parse(args)
	if *keyPath == "" || *pubPath == "" {
		fmt.Fprintln(os.Stderr, "age keygen requires --key and --pub")
		os.Exit(2)
	}
	for _, p := range []string{*keyPath, *pubPath} {
		if _, err := os.Stat(p); err == nil {
			fmt.Fprintf(os.Stderr, "age keygen: %s already exists (refusing to overwrite)\n", p)
			os.Exit(1)
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(os.Stderr, "age keygen:", err)
			os.Exit(1)
		}
	}
	identity, recipient, err := agecfg.GenerateKey()
	if err != nil {
		fmt.Fprintln(os.Stderr, "age keygen:", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(*keyPath), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "age keygen:", err)
		os.Exit(1)
	}
	if err := writeFileAtomic(*keyPath, []byte(identity+"\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "age keygen:", err)
		os.Exit(1)
	}
	if err := writeFileAtomic(*pubPath, []byte(recipient+"\n"), 0o644); err != nil {
		_ = os.Remove(*keyPath)
		fmt.Fprintln(os.Stderr, "age keygen:", err)
		os.Exit(1)
	}
	fmt.Printf("key=%s\nrecipient=%s\n", *keyPath, recipient)
}

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func readRecipients(recipients []string, recipientFile string) ([]string, error) {
	out := append([]string(nil), recipients...)
	if recipientFile != "" {
		raw, err := os.ReadFile(recipientFile)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				out = append(out, line)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("at least one recipient is required")
	}
	return out, nil
}

func runAgeSeal(args []string) {
	fs := flag.NewFlagSet("age seal", flag.ExitOnError)
	inPath := fs.String("in", "", "plaintext input path")
	outPath := fs.String("out", "", "encrypted output path")
	recipientFile := fs.String("recipient-file", "", "file containing age recipients")
	verifyKey := fs.String("key", "", "optional age identity used to verify the ciphertext before writing")
	var recipients stringListFlag
	fs.Var(&recipients, "recipient", "age recipient (repeatable)")
	_ = fs.Parse(args)
	if *inPath == "" || *outPath == "" {
		fmt.Fprintln(os.Stderr, "age seal requires --in and --out")
		os.Exit(2)
	}
	plain, err := os.ReadFile(*inPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "age seal:", err)
		os.Exit(1)
	}
	list, err := readRecipients(recipients, *recipientFile)
	if err != nil {
		clear(plain)
		fmt.Fprintln(os.Stderr, "age seal:", err)
		os.Exit(1)
	}
	cipher, err := agecfg.Encrypt(plain, list...)
	if err != nil {
		clear(plain)
		fmt.Fprintln(os.Stderr, "age seal:", err)
		os.Exit(1)
	}
	if *verifyKey != "" {
		identity, err := agecfg.ReadIdentityFile(*verifyKey)
		if err == nil {
			var check []byte
			check, err = agecfg.Decrypt(cipher, identity)
			if err == nil {
				if !bytes.Equal(check, plain) {
					err = errors.New("decrypted plaintext mismatch")
				}
				clear(check)
			}
		}
		if err != nil {
			clear(plain)
			fmt.Fprintln(os.Stderr, "age seal: verify:", err)
			os.Exit(1)
		}
	}
	clear(plain)
	if err := writeFileAtomic(*outPath, cipher, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "age seal:", err)
		os.Exit(1)
	}
	fmt.Printf("sealed %s -> %s (recipients=%d)\n", *inPath, *outPath, len(list))
}

func runAgeDecrypt(args []string) {
	fs := flag.NewFlagSet("age decrypt", flag.ExitOnError)
	inPath := fs.String("in", "", "encrypted input path")
	outPath := fs.String("out", "", "plaintext output path")
	keyPath := fs.String("key", "", "age identity file")
	_ = fs.Parse(args)
	if *inPath == "" || *outPath == "" || *keyPath == "" {
		fmt.Fprintln(os.Stderr, "age decrypt requires --in, --out and --key")
		os.Exit(2)
	}
	cipher, err := os.ReadFile(*inPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "age decrypt:", err)
		os.Exit(1)
	}
	identity, err := agecfg.ReadIdentityFile(*keyPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "age decrypt:", err)
		os.Exit(1)
	}
	plain, err := agecfg.Decrypt(cipher, identity)
	if err != nil {
		fmt.Fprintln(os.Stderr, "age decrypt:", err)
		os.Exit(1)
	}
	if err := writeFileAtomic(*outPath, plain, 0o600); err != nil {
		clear(plain)
		fmt.Fprintln(os.Stderr, "age decrypt:", err)
		os.Exit(1)
	}
	clear(plain)
	fmt.Printf("decrypted %s -> %s\n", *inPath, *outPath)
}

func runAgeRewrap(args []string) {
	fs := flag.NewFlagSet("age rewrap", flag.ExitOnError)
	inPath := fs.String("in", "", "encrypted input path")
	outPath := fs.String("out", "", "encrypted output path")
	oldKeyPath := fs.String("old-key", "", "old age identity file")
	newKeyPath := fs.String("new-key", "", "new age identity file")
	_ = fs.Parse(args)
	if *inPath == "" || *outPath == "" || *oldKeyPath == "" || *newKeyPath == "" {
		fmt.Fprintln(os.Stderr, "age rewrap requires --in, --out, --old-key and --new-key")
		os.Exit(2)
	}
	cipher, err := os.ReadFile(*inPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "age rewrap:", err)
		os.Exit(1)
	}
	oldIdentity, err := agecfg.ReadIdentityFile(*oldKeyPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "age rewrap:", err)
		os.Exit(1)
	}
	newIdentity, err := agecfg.ReadIdentityFile(*newKeyPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "age rewrap:", err)
		os.Exit(1)
	}
	plain, err := agecfg.Decrypt(cipher, oldIdentity)
	if err != nil {
		fmt.Fprintln(os.Stderr, "age rewrap:", err)
		os.Exit(1)
	}
	newID, err := age.ParseX25519Identity(newIdentity)
	if err != nil {
		clear(plain)
		fmt.Fprintln(os.Stderr, "age rewrap:", err)
		os.Exit(1)
	}
	rewrapped, err := agecfg.Encrypt(plain, newID.Recipient().String())
	if err != nil {
		clear(plain)
		fmt.Fprintln(os.Stderr, "age rewrap:", err)
		os.Exit(1)
	}
	check, err := agecfg.Decrypt(rewrapped, newIdentity)
	if err != nil || !bytes.Equal(check, plain) {
		clear(plain)
		clear(check)
		fmt.Fprintln(os.Stderr, "age rewrap: verification failed")
		os.Exit(1)
	}
	clear(plain)
	clear(check)
	if err := writeFileAtomic(*outPath, rewrapped, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "age rewrap:", err)
		os.Exit(1)
	}
	fmt.Printf("rewrapped %s -> %s\n", *inPath, *outPath)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
