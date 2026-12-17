package web

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
)

const oidcEnv = "SCORIX_WEB_OIDC_"

const oidcMaxAgeKey = "MAX_AGE_DAYS"

var oidcKeys = []string{"ISSUER", "CLIENT_ID", "CLIENT_SECRET", "CLIENT_SECRET_FILE", "SCOPES", "REDIRECT_URL", "USER_CLAIM", "GROUPS_CLAIM",
	"LABEL", "ALLOWED_GROUPS", "ALLOWED_DOMAINS", "APPROVAL", "EMAIL_TRUSTED", "MFA_ACR", "MFA_AMR"}

// ProviderEnv is the prefix of the variables of the provider called name, "" for the unnamed set.
func ProviderEnv(name string) string {
	if name == "" {
		return oidcEnv
	}
	return oidcEnv + name + "_"
}

func splitOIDCKey(rest string) (name string, known bool) {
	if slices.Contains(oidcKeys, rest) {
		return "", true
	}
	for _, k := range oidcKeys {
		if name, ok := strings.CutSuffix(rest, "_"+k); ok && name != "" {
			return name, true
		}
	}
	return "", false
}

func checkOIDCKeys(environ []string) error {
	sets := map[string]bool{}
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		rest, _ := strings.CutPrefix(key, oidcEnv)
		if rest == "ISSUER" {
			sets[""] = true
		} else if name, ok := strings.CutSuffix(rest, "_ISSUER"); ok {
			sets[name] = true
		}
	}
	for _, kv := range environ {
		key, value, _ := strings.Cut(kv, "=")
		rest, ok := strings.CutPrefix(key, oidcEnv)
		if !ok || value == "" || rest == oidcMaxAgeKey {
			continue
		}
		name, known := splitOIDCKey(rest)
		if !known {
			return fmt.Errorf("web: %s is no variable of an OIDC provider; after %s or %s<NAME>_ comes one of %s", key, oidcEnv, oidcEnv, strings.Join(oidcKeys, ", "))
		}
		if !sets[name] {
			return fmt.Errorf("web: %s configures a provider with no %sISSUER", key, ProviderEnv(name))
		}
	}
	return nil
}

func envFlag(getenv func(string) string, name string) (bool, error) {
	switch v := getenv(name); v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("web: %s is %q; set 1 or leave it unset", name, v)
	}
}

// ProvidersFromEnv reads the unnamed SCORIX_WEB_OIDC_* set and one SCORIX_WEB_OIDC_<NAME>_* set
// per name that has an _ISSUER, from environ as os.Environ lists it. A SCORIX_WEB_OIDC_* name it
// does not know, or of a set with no _ISSUER, is an error naming it.
func ProvidersFromEnv(getenv func(string) string, environ []string) ([]Provider, error) {
	if err := checkOIDCKeys(environ); err != nil {
		return nil, err
	}
	var names []string
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		name, ok := strings.CutPrefix(key, oidcEnv)
		if !ok {
			continue
		}
		if name, ok = strings.CutSuffix(name, "_ISSUER"); ok && name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if getenv(oidcEnv+"ISSUER") != "" {
		names = append([]string{""}, names...)
	}
	var out []Provider
	for _, name := range names {
		prefix := ProviderEnv(name)
		if getenv(prefix+"ISSUER") == "" {
			continue
		}
		secret := getenv(prefix + "CLIENT_SECRET")
		if file := getenv(prefix + "CLIENT_SECRET_FILE"); file != "" {
			raw, err := os.ReadFile(file)
			if err != nil {
				return nil, fmt.Errorf("web: %sCLIENT_SECRET_FILE: %w", prefix, err)
			}
			secret = strings.TrimSpace(string(raw))
		}
		approval, err := envFlag(getenv, prefix+"APPROVAL")
		if err != nil {
			return nil, err
		}
		trusted, err := envFlag(getenv, prefix+"EMAIL_TRUSTED")
		if err != nil {
			return nil, err
		}
		out = append(out, Provider{
			Name:         strings.ToLower(name),
			Label:        getenv(prefix + "LABEL"),
			Issuer:       getenv(prefix + "ISSUER"),
			ClientID:     getenv(prefix + "CLIENT_ID"),
			ClientSecret: secret,
			Scopes:       strings.FieldsFunc(getenv(prefix+"SCOPES"), func(r rune) bool { return r == ' ' || r == ',' }),
			RedirectURL:  getenv(prefix + "REDIRECT_URL"),
			UserClaim:    getenv(prefix + "USER_CLAIM"),
			GroupsClaim:  getenv(prefix + "GROUPS_CLAIM"),
			Admit: Admission{AllowedGroups: groupList(getenv(prefix + "ALLOWED_GROUPS")),
				AllowedDomains: envList(getenv(prefix + "ALLOWED_DOMAINS")), Approval: approval, EmailTrusted: trusted},
			MFA: AcceptedMFA{ACR: envList(getenv(prefix + "MFA_ACR")), AMR: envList(getenv(prefix + "MFA_AMR"))},
		})
	}
	return out, nil
}

func groupList(v string) []string {
	var out []string
	for _, g := range strings.Split(v, ",") {
		if g = strings.TrimSpace(g); g != "" {
			out = append(out, g)
		}
	}
	return out
}

func envList(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == ',' })
}
