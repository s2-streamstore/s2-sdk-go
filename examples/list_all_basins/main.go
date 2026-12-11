package main

import (
	"context"
	"fmt"
	"log"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatal(err)
	}

	// Print the first 10 basins; ListAll fetches more pages as needed.
	count := 0
	for basin, err := range client.Basins.ListAll(context.Background(), nil) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(basin.Name)
		if count++; count == 10 {
			break
		}
	}
}
