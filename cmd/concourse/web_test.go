package main

import (
	"crypto/rand"
	"crypto/rsa"
	"testing"

	"github.com/concourse/concourse/atc/atccmd"
	"github.com/concourse/flag/v2"
)

// `concourse web` makes itself a session signing key when it is given none,
// and says so: what the web derives from that key for other processes to
// rely on (the step channel's trust anchor) cannot be derived from a key no
// other process holds, and the web refuses it by this mark.
func TestAWebThatGeneratesItsSessionSigningKeySaysSo(t *testing.T) {
	generated := &WebCommand{RunCommand: &atccmd.RunCommand{}}
	generated.RunCommand.Auth.AuthFlags.Clients = map[string]string{}
	if err := generated.populateSharedFlags(); err != nil {
		t.Fatal(err)
	}
	if generated.RunCommand.Auth.AuthFlags.SigningKey == nil || !generated.RunCommand.SessionSigningKeyGenerated {
		t.Error("a web given no session signing key did not mark the one it generated")
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	given := &WebCommand{RunCommand: &atccmd.RunCommand{}}
	given.RunCommand.Auth.AuthFlags.Clients = map[string]string{}
	given.RunCommand.Auth.AuthFlags.SigningKey = &flag.PrivateKey{PrivateKey: key}
	if err := given.populateSharedFlags(); err != nil {
		t.Fatal(err)
	}
	if given.RunCommand.SessionSigningKeyGenerated || given.RunCommand.Auth.AuthFlags.SigningKey.PrivateKey != key {
		t.Error("a web given a session signing key marked it generated, or replaced it")
	}
}
