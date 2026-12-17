package auth

import (
	"os"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity/password"
)

var cheapArgon2ForTests = password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}

func TestMain(m *testing.M) {
	password.Current = cheapArgon2ForTests
	app.InstallTestHooks()
	os.Exit(m.Run())
}
