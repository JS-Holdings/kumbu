package docker

import (
	"bufio"
	"context"
	"reflect"
	"testing"
	"time"
)

// cat gives an echo pipe: whatever the "client" writes comes back — enough
// to prove the net.Conn plumbing over subprocess stdio works.
func TestExecConnRoundtrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := startExecConn(ctx, "cat")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET /_ping HTTP/1.1\r\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if line != "GET /_ping HTTP/1.1\r\n" {
		t.Fatalf("echo got %q", line)
	}
}

func TestSSHArgs(t *testing.T) {
	got, err := sshArgs("ssh://deploy@10.0.0.11")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", "deploy@10.0.0.11", "docker", "system", "dial-stdio"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	got, err = sshArgs("ssh://deploy@web-1:2222")
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-p", "2222", "--", "deploy@web-1", "docker", "system", "dial-stdio"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("with port got %v", got)
	}
	if _, err := sshArgs("ssh://"); err == nil {
		t.Fatal("empty ssh address should fail")
	}
}
