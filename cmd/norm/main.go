package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("norm dev")
		return
	}
	fmt.Println("norm: usage: norm version")
}
