package prstack_test

import (
	"fmt"
	"log"

	"github.com/raggi/prstack"
)

func ExampleLoad() {
	stack, err := prstack.Load(prstack.Options{
		Dir: "/path/to/repo",
	})
	if err != nil {
		log.Fatal(err)
	}

	report, err := stack.Sync(prstack.SyncOptions{
		DryRun: true,
		Log:    func(format string, args ...any) { fmt.Printf(format+"\n", args...) },
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("planned %d entries\n", len(report.Entries))
}

func ExampleManifest_Serialize() {
	man := prstack.Manifest{
		Stack:  "feat/auth",
		Branch: "feat/auth-9a1b2c3d",
		PR:     101,
		Slot:   1,
		Title:  "Add token parser",
	}
	fmt.Println(man.Serialize())
	// Output:
	// <!-- prstack v1
	// stack: feat/auth
	// branch: feat/auth-9a1b2c3d
	// pr: 101
	// slot: 1
	// title: Add token parser
	// -->
}

func ExampleParseManifest() {
	body := "Parse bearer tokens.\n\n<!-- prstack v1\nstack: feat/auth\nbranch: feat/auth-9a1b2c3d\npr: 101\ntitle: Add token parser\n-->"
	man, ok := prstack.ParseManifest(body)
	fmt.Println(ok, man.Stack, man.Branch, man.PR)
	// Output:
	// true feat/auth feat/auth-9a1b2c3d 101
}

func ExampleStripManifest() {
	body := "Parse bearer tokens.\n\n<!-- prstack v1\nstack: feat/auth\nbranch: feat/auth-9a1b2c3d\ntitle: Add token parser\n-->"
	fmt.Println(prstack.StripManifest(body))
	// Output:
	// Parse bearer tokens.
}
