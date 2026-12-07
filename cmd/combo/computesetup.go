package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ArulGandhi/devcontainer-mcp/internal/compute"
)

// computeCmd stores credentials for outside compute. They live in STATE/secrets, readable only by the
// service user: agents use the providers through combo and never see the keys.
func computeCmd(args []string) error {
	if len(args) < 2 || args[0] != "setup" {
		return errors.New(`usage:
  sudo combo compute setup gh                           (paste a GitHub token, or: gh auth token | ssh HOST sudo combo compute setup gh)
  sudo combo compute setup kaggle -username NAME        (then paste the API token from kaggle.com/settings)
  sudo combo compute setup colab -adc FILE              (FILE from: gcloud auth application-default login --scopes=openid,https://www.googleapis.com/auth/cloud-platform,https://www.googleapis.com/auth/userinfo.email,https://www.googleapis.com/auth/colaboratory)
  sudo combo compute setup codespaces -repo OWNER/REPO [-machine standardLinux32gb]   (then paste a GitHub token with the codespace scope)
These are your logins: combo uses them for the compute tool, and each agent's repl gets them too
(GH_TOKEN, KAGGLE_*, GOOGLE_APPLICATION_CREDENTIALS) in a file only that agent can read.
Restart afterwards: sudo systemctl restart combo`)
	}
	dir := stateDir()
	secrets := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		return err
	}
	var cfg compute.Config
	cfgPath := filepath.Join(dir, "compute.json")
	if raw, err := os.ReadFile(cfgPath); err == nil {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return err
		}
	}
	fs := flag.NewFlagSet("compute setup", flag.ContinueOnError)
	username := fs.String("username", "", "Kaggle user name")
	adc := fs.String("adc", "", "Google application-default credentials JSON for Colab")
	repo := fs.String("repo", "", "repository to create codespaces from")
	machine := fs.String("machine", "", "codespace machine type")
	provider := args[1]
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	var files []string
	switch provider {
	case "kaggle":
		if *username == "" {
			return errors.New("-username is required")
		}
		tok, err := readSecret("Kaggle API token: ")
		if err != nil {
			return err
		}
		cfg.Kaggle.Username = *username
		files = append(files, filepath.Join(secrets, "kaggle.env"))
		if err := os.WriteFile(files[0], []byte(fmt.Sprintf("KAGGLE_USERNAME=%s\nKAGGLE_API_TOKEN=%s\n", *username, tok)), 0o600); err != nil {
			return err
		}
	case "colab":
		if *adc == "" {
			return errors.New("-adc FILE is required")
		}
		raw, err := os.ReadFile(*adc)
		if err != nil {
			return err
		}
		if !json.Valid(raw) {
			return errors.New("the -adc file is not JSON")
		}
		cred := filepath.Join(secrets, "colab-adc.json")
		files = append(files, cred, filepath.Join(secrets, "colab.env"))
		if err := os.WriteFile(cred, raw, 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(files[1], []byte("GOOGLE_APPLICATION_CREDENTIALS="+cred+"\n"), 0o600); err != nil {
			return err
		}
		cfg.Colab.Auth = "adc"
	case "gh":
		tok, err := readSecret("GitHub token (or pipe one in: gh auth token | sudo combo compute setup gh): ")
		if err != nil {
			return err
		}
		files = append(files, filepath.Join(secrets, "gh.env"))
		if err := os.WriteFile(files[0], []byte("GH_TOKEN="+tok+"\n"), 0o600); err != nil {
			return err
		}
	case "codespaces":
		if *repo == "" {
			return errors.New("-repo OWNER/REPO is required")
		}
		tok, err := readSecret("GitHub token (codespace scope): ")
		if err != nil {
			return err
		}
		cfg.Codespaces.Repo, cfg.Codespaces.Machine = *repo, *machine
		files = append(files, filepath.Join(secrets, "gh.env"))
		if err := os.WriteFile(files[0], []byte("GH_TOKEN="+tok+"\n"), 0o600); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown provider %q (gh, kaggle, colab, codespaces)", provider)
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(cfgPath, raw, 0o640); err != nil {
		return err
	}
	files = append(files, cfgPath, secrets)
	// When run with sudo for the system service, hand the files to the service user.
	if os.Geteuid() == 0 && dir == systemStateDir {
		u, err := user.Lookup("combo")
		if err != nil {
			return err
		}
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		for _, f := range files {
			if err := os.Chown(f, uid, gid); err != nil {
				return err
			}
		}
	}
	fmt.Fprintf(os.Stderr, "%s is set up. Restart combo to use it (sudo systemctl restart combo).\n", provider)
	return nil
}

func readSecret(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" || strings.ContainsAny(line, " \t\n") {
		return "", errors.New("no token given")
	}
	return line, nil
}
