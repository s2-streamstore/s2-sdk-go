package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	basinName := os.Getenv("S2_BASIN")
	if basinName == "" {
		log.Fatal("S2_BASIN is required")
	}

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatal(err)
	}

	issuedToken, err := client.AccessTokens.Issue(context.Background(), s2.IssueAccessTokenArgs{
		ID: "ro-token",
		Scope: s2.AccessTokenScope{
			OpGroups: &s2.PermittedOperationGroups{
				Account: &s2.ReadWritePermissions{Read: true},
			},
			Ops:     []string{s2.OperationCreateStream},
			Streams: &s2.ResourceSet{Prefix: new("audit")},
			Basins:  &s2.ResourceSet{Exact: new(basinName)},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("Issued access token:", issuedToken.AccessToken)
}
