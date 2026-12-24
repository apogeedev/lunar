//go:build darwin && desktop && fixture && fixturehidden

package main

import (
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestHiddenDriverRejectsInteractiveRequests(t *testing.T) {
	client, driver := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer driver.Close()
		qaRequests(driver)
	}()
	defer func() {
		client.Close()
		<-done
	}()
	if err := client.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	in, out := json.NewDecoder(client), json.NewEncoder(client)
	var hello struct{ PID int }
	if err := in.Decode(&hello); err != nil || hello.PID <= 0 {
		t.Fatalf("driver greeting = %+v, %v", hello, err)
	}
	assertDenied := func(id int, op, want string) {
		t.Helper()
		if err := out.Encode(map[string]any{"id": id, "op": op, "step": "unknown"}); err != nil {
			t.Fatal(err)
		}
		var answer struct {
			ID    int
			Error string
		}
		if err := in.Decode(&answer); err != nil || answer.ID != id || answer.Error != want {
			t.Fatalf("%q: response = %+v, %v", op, answer, err)
		}
	}
	for id, op := range []string{"eval", "key", "chooseFolder", "cancelFolder", "alert", "notificationClick", "environment", "unknown"} {
		assertDenied(id+1, op, "operation forbidden in a hidden fixture")
	}
	assertDenied(20, "probe", "unknown hidden probe step")
}
