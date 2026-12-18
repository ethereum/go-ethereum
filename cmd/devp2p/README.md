# The devp2p command

The devp2p command line tool is a utility for low-level peer-to-peer debugging and
protocol development purposes. It can do many things.

### ENR Decoding

Use `devp2p enrdump <base64>` to verify and display an Ethereum Node Record.

### Node Key Management

The `devp2p key ...` command family deals with node key files.

Run `devp2p key generate mynode.key` to create a new node key in the `mynode.key` file.

Run `devp2p key to-enode mynode.key -ip 127.0.0.1 -tcp 30303` to create an enode:// URL
corresponding to the given node key and address information.

### Maintaining DNS Discovery Node Lists

The devp2p command can create and publish DNS discovery node lists.

Run `devp2p dns sign <directory>` to update the signature of a DNS discovery tree.

Run `devp2p dns sync <enrtree-URL>` to download a complete DNS discovery tree.

Run `devp2p dns to-cloudflare <directory>` to publish a tree to CloudFlare DNS.

Run `devp2p dns to-route53 <directory>` to publish a tree to Amazon Route53.

You can find more information about these commands in the [DNS Discovery Setup Guide][dns-tutorial].

### Node Set Utilities

There are several commands for working with JSON node set files. These files are generated
by the discovery crawlers and DNS client commands. Node sets also used as the input of the
DNS deployer commands.

Run `devp2p nodeset info <nodes.json>` to display statistics of a node set.

Run `devp2p nodeset filter <nodes.json> <filter flags...>` to write a new, filtered node
set to standard output. The following filters are supported:

- `-limit <N>` limits the output set to N entries, taking the top N nodes by score
- `-ip <CIDR>` filters nodes by IP subnet
- `-min-age <duration>` filters nodes by 'first seen' time
- `-eth-network <mainnet/sepolia/hoodi>` filters nodes by "eth" ENR entry
- `-les-server` filters nodes by LES server support
- `-snap` filters nodes by snap protocol support

For example, given a node set in `nodes.json`, you could create a filtered set containing
up to 20 eth mainnet nodes which also support snap sync using this command:

    devp2p nodeset filter nodes.json -eth-network mainnet -snap -limit 20

### Discovery v4 Utilities

The `devp2p discv4 ...` command family deals with the [Node Discovery v4][discv4]
protocol.

Run `devp2p discv4 ping <enode/ENR>` to ping a node.

Run `devp2p discv4 resolve <enode/ENR>` to find the most recent node record of a node in
the DHT.

Run `devp2p discv4 crawl <nodes.json path>` to create or update a JSON node set.

### Discovery v5 Utilities

The `devp2p discv5 ...` command family deals with the [Node Discovery v5][discv5]
protocol. This protocol is currently under active development.

Run `devp2p discv5 ping <ENR>` to ping a node.

Run `devp2p discv5 resolve <ENR>` to find the most recent node record of a node in
the discv5 DHT.

Run `devp2p discv5 listen` to run a Discovery v5 node. The node always serves topic
discovery as a registrar. Add `--topic-register <topic>` to register a topic, or
`--topic-search <topic>` to log the nodes found for it. Both can be repeated and take
comma-separated lists. With `--rpc <addr>`, the node also serves `discv5_registerTopic`,
`discv5_unregisterTopic`, `discv5_topicNodes`, `discv5_topicSearch` and
`discv5_nodeTable`. Flags and RPC methods take a topic as a string: `0x` followed by 64
hex digits is the topic hash itself, any other string is a name and the topic is its
SHA-256.

Run `devp2p discv5 crawl <nodes.json path>` to create or update a JSON node set containing
discv5 nodes.

### Combined Discovery

Run `devp2p discovery listen` to run a node speaking all supported discovery protocol
versions (currently discv4 and discv5) on a single UDP port. For a single-protocol node, use
`devp2p discv4 listen` or `devp2p discv5 listen`. Add `--rpc <addr>` to expose the
per-protocol HTTP API (`discv4_*`, `discv5_*`).

Add the global `--metrics` flag to any listen command to collect metrics. They are served
at `/debug/metrics/prometheus` (and `/debug/metrics` as expvar JSON) on
`--metrics.addr`:`--metrics.port`, default `127.0.0.1:6060`. The `discover/*` series
report table size per bucket, bytes in and out, received packets per message type, and
dropped packets per protocol version. The `--metrics.influxdb*` flags also work and push the
same series to InfluxDB, under the `geth.` prefix.

### Discovery Test Suites

The devp2p command also contains interactive test suites for Discovery v4 and Discovery
v5.

To run these tests against your implementation, you need to set up a networking
environment where two separate UDP listening addresses are available on the same machine.
The two listening addresses must also be routed such that they are able to reach the node
you want to test.

For example, if you want to run the test on your local host, and the node under test is
also on the local host, you need to assign two IP addresses (or a larger range) to your
loopback interface. On macOS, this can be done by executing the following command:

    sudo ifconfig lo0 add 127.0.0.2

You can now run either test suite as follows: Start the node under test first, ensuring
that it won't talk to the Internet (i.e. disable bootstrapping). An easy way to prevent
unintended connections to the global DHT is listening on `127.0.0.1`.

Now get the ENR of your node and store it in the `NODE` environment variable.

Start the test by running `devp2p discv5 test -listen1 127.0.0.1 -listen2 127.0.0.2 $NODE`.

### Eth Protocol Test Suite

The Eth Protocol test suite is a conformance test suite for the [eth protocol][eth].

To run the eth protocol test suite against your implementation, the node needs to be initialized
with our test chain. The chain files are located in `./cmd/devp2p/internal/ethtest/testdata`.

1. initialize the geth node with the `genesis.json` file
2. import blocks from `chain.rlp`
3. run the client using the resulting database. For geth, use a command like the one below:

    geth \
        --datadir <datadir>            \
        --nodiscover                   \
        --nat=none                     \
        --networkid 3503995874084926   \
        --verbosity 5                  \
        --authrpc.jwtsecret jwt.secret

Note that the tests also require access to the engine API.
The test suite can now be executed using the devp2p tool.

    devp2p rlpx eth-test \
        --chain internal/ethtest/testdata   \
        --node enode://....                 \
        --engineapi http://127.0.0.1:8551   \
        --jwtsecret $(cat jwt.secret)

Repeat the above process (re-initialising the node) in order to run the Eth Protocol test suite again.


[eth]: https://github.com/ethereum/network-specs/blob/master/execution/eth.md
[dns-tutorial]: https://geth.ethereum.org/docs/developers/geth-developer/dns-discovery-setup
[discv4]: https://github.com/ethereum/network-specs/blob/master/discovery/discv4/discv4.md
[discv5]: https://github.com/ethereum/network-specs/blob/master/discovery/discv5/discv5.md
