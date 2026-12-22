package relsign

import "testing"

func TestSignVerify(t *testing.T) {
	pub, priv, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	otherPub, otherPriv, _ := Generate()
	keys, err := ParseKeys("# old and new\n" + otherPub + "\n\n" + pub + "\n")
	if err != nil || len(keys) != 2 {
		t.Fatalf("%v %v", keys, err)
	}
	msg := []byte("abc  manydb_1.0.0_linux_amd64.tar.gz\n")
	sig, err := Sign(priv+"\n", keys, msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(keys, msg, []byte(sig+"\n")); err != nil {
		t.Errorf("a good signature: %v", err)
	}
	if Verify(keys, append(msg, 'x'), []byte(sig)) == nil {
		t.Error("a changed message passed")
	}
	if Verify(keys[:1], msg, []byte(sig)) == nil {
		t.Error("another key's signature passed")
	}
	for _, bad := range []string{"", "not base64!", "YWJj"} {
		if Verify(keys, msg, []byte(bad)) == nil {
			t.Errorf("signature %q passed", bad)
		}
	}
	if Verify(nil, msg, []byte(sig)) == nil {
		t.Error("no trusted key, yet it passed")
	}
	if _, err := Sign(otherPriv, keys[1:], msg); err == nil {
		t.Error("signed with a key nobody trusts")
	}
}

func TestReleaseKeysFileParses(t *testing.T) {
	if _, err := Keys(); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseKeys("c2hvcnQ=\n"); err == nil {
		t.Error("a short key was accepted")
	}
}
