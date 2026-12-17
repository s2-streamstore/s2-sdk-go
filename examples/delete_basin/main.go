package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	basinName := s2.BasinName(os.Getenv("S2_BASIN"))
	if basinName == "" {
		log.Fatal("S2_BASIN is required")
	}

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatal(err)
	}

	if err := client.Basins.Delete(context.Background(), basinName); err != nil {
		log.Fatal(err)
	}
	fmt.Println("Deletion requested")
}
