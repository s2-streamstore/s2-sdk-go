package main

import (
	"context"
	"encoding/json"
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
	ctx := context.Background()

	basinInfo, err := client.Basins.Create(ctx, s2.CreateBasinArgs{
		Basin: basinName,
		Config: &s2.BasinConfig{
			DefaultStreamConfig: &s2.StreamConfig{
				RetentionPolicy: &s2.RetentionPolicy{Age: new(uint64(10 * 24 * 3600))},
			},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	printJSON(basinInfo)

	basinConfig, err := client.Basins.GetConfig(ctx, basinName)
	if err != nil {
		log.Fatal(err)
	}
	printJSON(basinConfig)
}

func printJSON(v any) {
	out, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(out))
}
