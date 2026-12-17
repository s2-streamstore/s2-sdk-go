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

	config, err := client.Basins.Reconfigure(context.Background(), s2.ReconfigureBasinArgs{
		Basin: basinName,
		Config: s2.BasinReconfiguration{
			DefaultStreamConfig: &s2.StreamReconfiguration{
				StorageClass: new("standard"),
				Timestamping: &s2.TimestampingReconfiguration{Uncapped: new(true)},
			},
			CreateStreamOnRead: new(true),
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	out, _ := json.MarshalIndent(config, "", "  ")
	fmt.Println(string(out))
}
