// Copyright 2020 The go-ethereum Authors
// This file is part of go-ethereum.
//
// go-ethereum is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// go-ethereum is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with go-ethereum. If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/cmd/devp2p/internal/v5test"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p/discover"
	"github.com/ethereum/go-ethereum/p2p/discover/topicindex"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/urfave/cli/v2"
)

var (
	discv5Command = &cli.Command{
		Name:  "discv5",
		Usage: "Node Discovery v5 tools",
		Subcommands: []*cli.Command{
			discv5PingCommand,
			discv5ResolveCommand,
			discv5CrawlCommand,
			discv5TestCommand,
			discv5ListenCommand,
		},
	}
	discv5PingCommand = &cli.Command{
		Name:   "ping",
		Usage:  "Sends ping to a node",
		Action: discv5Ping,
		Flags:  discoveryNodeFlags,
	}
	discv5ResolveCommand = &cli.Command{
		Name:   "resolve",
		Usage:  "Finds a node in the DHT",
		Action: discv5Resolve,
		Flags:  discoveryNodeFlags,
	}
	discv5CrawlCommand = &cli.Command{
		Name:   "crawl",
		Usage:  "Updates a nodes.json file with random nodes found in the DHT",
		Action: discv5Crawl,
		Flags: slices.Concat(discoveryNodeFlags, []cli.Flag{
			crawlTimeoutFlag,
			crawlParallelismFlag,
		}),
	}
	discv5TestCommand = &cli.Command{
		Name:   "test",
		Usage:  "Runs protocol tests against a node",
		Action: discv5Test,
		Flags: []cli.Flag{
			testPatternFlag,
			testTAPFlag,
			testListen1Flag,
			testListen2Flag,
		},
	}
	discv5ListenCommand = &cli.Command{
		Name:   "listen",
		Usage:  "Runs a node",
		Action: discv5Listen,
		Flags: slices.Concat(discoveryNodeFlags, []cli.Flag{
			topicRegisterFlag,
			topicSearchFlag,
			httpAddrFlag,
		}),
	}
)

var (
	topicRegisterFlag = &cli.StringSliceFlag{
		Name:  "topic-register",
		Usage: "Registers a topic, by name (SHA-256) or 0x-prefixed hash",
	}
	topicSearchFlag = &cli.StringSliceFlag{
		Name:  "topic-search",
		Usage: "Searches a topic, by name (SHA-256) or 0x-prefixed hash, and logs the nodes found",
	}
)

func discv5Ping(ctx *cli.Context) error {
	n := getNodeArg(ctx)
	disc, _ := startV5(ctx)
	defer disc.Close()

	_, err := disc.Ping(n)
	fmt.Println(err)
	return nil
}

func discv5Resolve(ctx *cli.Context) error {
	n := getNodeArg(ctx)
	disc, _ := startV5(ctx)
	defer disc.Close()

	fmt.Println(disc.Resolve(n))
	return nil
}

func discv5Crawl(ctx *cli.Context) error {
	if ctx.NArg() < 1 {
		return errors.New("need nodes file as argument")
	}
	nodesFile := ctx.Args().First()
	inputSet := make(nodeSet)
	if common.FileExist(nodesFile) {
		inputSet = loadNodesJSON(nodesFile)
	}

	disc, config := startV5(ctx)
	defer disc.Close()

	c, err := newCrawler(inputSet, config.Bootnodes, disc, disc.RandomNodes())
	if err != nil {
		return err
	}
	c.revalidateInterval = 10 * time.Minute
	output := c.run(ctx.Duration(crawlTimeoutFlag.Name), ctx.Int(crawlParallelismFlag.Name))
	writeNodesJSON(nodesFile, output)
	return nil
}

// discv5Test runs the protocol test suite.
func discv5Test(ctx *cli.Context) error {
	suite := &v5test.Suite{
		Dest:    getNodeArg(ctx),
		Listen1: ctx.String(testListen1Flag.Name),
		Listen2: ctx.String(testListen2Flag.Name),
	}
	return runTests(ctx, suite.AllTests())
}

func discv5Listen(ctx *cli.Context) error {
	register := mustParseTopics(ctx.StringSlice(topicRegisterFlag.Name))
	searchNames := ctx.StringSlice(topicSearchFlag.Name)
	search := mustParseTopics(searchNames)

	disc, _ := startV5(ctx)
	defer disc.Close()

	fmt.Println(disc.Self())

	for _, topic := range register {
		disc.RegisterTopic(topic, 0)
	}
	for i, name := range searchNames {
		it := disc.TopicSearch(search[i], 0)
		defer it.Close()
		go func() {
			for it.Next() {
				n := it.Node()
				log.Info("Found topic node", "topic", name, "id", n.ID(), "enr", n.String())
			}
		}()
	}

	api := &discAPI{
		discv5API:     &discv5API{disc},
		searchTimeout: defaultSearchTimeout,
	}
	return runRPCServer(ctx.String(httpAddrFlag.Name), map[string]any{"discv5": api})
}

// startV5 starts an ephemeral discovery v5 node.
func startV5(ctx *cli.Context) (*discover.UDPv5, discover.Config) {
	ln, config := makeDiscoveryConfig(ctx)
	socket := listen(ctx, ln)
	disc, err := discover.ListenV5(socket, ln, config)
	if err != nil {
		exit(err)
	}
	return disc, config
}

// parseTopic returns the topic given by s: 0x followed by 64 hex digits is the
// topic hash itself, any other string is a name hashed with SHA-256.
func parseTopic(s string) (topicindex.TopicID, error) {
	if s == "" {
		return topicindex.TopicID{}, errors.New("empty topic")
	}
	if len(s) == 66 && strings.HasPrefix(s, "0x") {
		if b, err := hex.DecodeString(s[2:]); err == nil {
			return topicindex.TopicID(b), nil
		}
	}
	return sha256.Sum256([]byte(s)), nil
}

func mustParseTopics(names []string) []topicindex.TopicID {
	topics := make([]topicindex.TopicID, len(names))
	for i, name := range names {
		topic, err := parseTopic(name)
		if err != nil {
			exit(fmt.Errorf("invalid topic %q: %v", name, err))
		}
		topics[i] = topic
	}
	return topics
}

type discv5API struct {
	host *discover.UDPv5
}

func (api *discv5API) LookupRandom(ctx context.Context, n int) []*enode.Node {
	n = min(n, maxLookupResults)
	it := api.host.RandomNodes()
	defer it.Close()
	go func() {
		<-ctx.Done()
		it.Close()
	}()
	return enode.ReadNodes(it, n)
}

func (api *discv5API) Self() *enode.Node {
	return api.host.Self()
}

// --- Topic discovery RPC API ---

const defaultSearchTimeout = 120 * time.Second

type discAPI struct {
	*discv5API
	searchTimeout time.Duration
}

func (api *discAPI) RegisterTopic(topic string, opID *uint64) error {
	id, err := parseTopic(topic)
	if err != nil {
		return err
	}
	var op uint64
	if opID != nil {
		op = *opID
	}
	api.host.RegisterTopic(id, op)
	return nil
}

func (api *discAPI) UnregisterTopic(topic string) error {
	id, err := parseTopic(topic)
	if err != nil {
		return err
	}
	api.host.StopRegisterTopic(id)
	return nil
}

func (api *discAPI) NodeTable() []*enode.Node {
	return api.host.AllNodes()
}

func (api *discAPI) TopicNodes(topic string) ([]*enode.Node, error) {
	id, err := parseTopic(topic)
	if err != nil {
		return nil, err
	}
	return api.host.LocalTopicNodes(id), nil
}

func (api *discAPI) TopicSearch(topic string, numNodes int, opID *uint64) ([]enode.ID, error) {
	id, err := parseTopic(topic)
	if err != nil {
		return nil, err
	}
	var op uint64
	if opID != nil {
		op = *opID
	}

	it := api.host.TopicSearch(id, op)
	defer it.Close()

	var (
		nodesCh    = make(chan []enode.ID, 1)
		searchDone = make(chan struct{})
	)

	// Close the iterator when search is done or times out.
	go func() {
		timeout := time.NewTimer(api.searchTimeout)
		defer timeout.Stop()
		select {
		case <-timeout.C:
		case <-searchDone:
		}
		it.Close()
	}()

	// Read nodes from the iterator.
	// Stops early when numNodes unique results are collected.
	go func() {
		var results []enode.ID
		seen := make(map[enode.ID]struct{})
		for it.Next() {
			id := it.Node().ID()
			if _, ok := seen[id]; ok {
				continue
			}
			results = append(results, id)
			seen[id] = struct{}{}
			if numNodes > 0 && len(results) >= numNodes {
				break
			}
		}
		nodesCh <- results
		close(searchDone)
	}()

	return <-nodesCh, nil
}
