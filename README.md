# shinzo-rpc-prototype

Lets normal Ethereum tools read logs from a Shinzo host. You send it JSON RPC, it asks the host in GraphQL, and you get back what Geth would've sent.

It's a prototype, don't run it in production.

## Run it

```bash
# Ethereum mainnet, just block numbers, logs and the chain ID
# -fallback adds everything else like `cast block` and `cast call`
go run . -fallback https://ethereum-rpc.publicnode.com

# Ethereum testnet, same idea
go run . -network ethereum-testnet -fallback https://sepolia.drpc.org

# Base without a Shinzo host, the fallback answers everything
# go run . -network base-mainnet -fallback https://mainnet.base.org
#
# Base with your own Shinzo host, the public ones only have Ethereum mainnet
# go run . -network base-mainnet -host https://your-base-host/api/v0/graphql
#
# Any other EVM chain, use the host's collection prefix and the chain ID
# go run . -network Celo__Mainnet -chain-id 42220 -host https://your-celo-host/api/v0/graphql
```

```bash
curl -X POST http://127.0.0.1:8599 -d '{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}'
cast block-number -r http://127.0.0.1:8599

# fallback
cast block -r http://127.0.0.1:8599

# 2026/12/31 15:36:48 INFO call method=eth_blockNumber source=shinzo ok=true took=439.095375ms
# 2026/12/31 15:36:48 INFO call method=eth_blockNumber source=shinzo ok=true took=79.249791ms
# 2026/12/31 15:36:50 INFO call method=eth_getBlockByNumber source=fallback ok=true took=73.680042ms
```

## Pick a network

It's Ethereum mainnet unless you pass `-network`:

| `-network` | Chain ID |
|-|-|
| `ethereum-mainnet` | 1 |
| `ethereum-sepolia` | 11155111 |
| `ethereum-hoodi` | 560048 |
| `base-mainnet` | 8453 |
| `base-sepolia` | 84532 |
| `arbitrum-mainnet` | 42161 |
| `optimism-mainnet` | 10 |
| `polygon-mainnet` | 137 |

Any other EVM chain works too, like the Celo example above.

To get data from Shinzo you need a host that has that network. The default one only has Ethereum mainnet, and I couldn't find a public host for anything else yet, so the others are only tested against a fake host. If the host doesn't have it you'll see a warning at startup.

If your host named its collections differently, like `Arbitrum__One`, use that prefix with `-chain-id`.

## Add fallback nodes

Want everything else to work too? Give it some normal nodes to fall back on:

```bash
go run . \
  -fallback https://ethereum-rpc.publicnode.com \
  -fallback https://eth.drpc.org \
  -fallback https://cloudflare-eth.com
```

They have to be on the same network. If one says it's on another chain, it won't start.

It asks all of them at the same time and compares the answers. If any 2 disagree you get an error, not a guess. Nodes that are down get skipped, but at least 2 have to answer. With just one `-fallback` there's nothing to compare, so you get whatever it says.

Calls on `latest` can disagree for a moment when a new block lands and one node is behind. Retry, or use a block number.

Don't need the check? Add `-one-at-a-time`. It goes in order and uses the first node that answers, so it's fewer calls. Sending a transaction always works this way.

The fallback gets the whole call, not just the part Shinzo is missing. So if 1 block out of 10 isn't there, the node answers for all 10.

## What it answers

- `eth_blockNumber`
- `eth_getLogs`, up to 50 blocks at a time (change it with `-max-blocks`)
- `eth_chainId`, from the `-network` you picked, since most tools won't connect without it

Anything else is an error, or goes to the fallback. The `X-Shinzo-Source` header tells you who answered, like `shinzo` or `fallback`.

## Use it with cast

```bash
cast block-number --rpc-url http://127.0.0.1:8599
cast logs --rpc-url http://127.0.0.1:8599 --from-block latest --to-block latest 'Transfer(address indexed,address indexed,uint256)'
```

Always give `cast logs` a block range. Without one it asks for all of history, and you'll get an error. Use block numbers or `latest`, since a block hash makes cast look the block up first and that needs the fallback.

Stuff like `cast block`, `cast call` and `cast balance` needs the fallback too.

`go test ./...` runs the real cast against a fake host. It skips those tests if you don't have cast installed.

## Good to know

- It asks one host and trusts it. There's no 3 host comparison and it doesn't check signatures.
- Hosts only keep recent blocks, the one I tested had about 1,000. Older ranges are an error, not an empty list.
- Every block's signature says how many documents it covers. If the host doesn't hold them all yet, you get an error, never a short list. That happens now and then on the newest block, so just retry.
- It fetches whole blocks and filters here, because filtering by address on the host was way slower.

## Check it against a real node

Start it, then:

```bash
python3 compare.py http://127.0.0.1:8599 https://ethereum-rpc.publicnode.com

# Keep checking every log in each new block, Ctrl+C to stop
# python3 compare.py http://127.0.0.1:8599 https://ethereum-rpc.publicnode.com --poll
```

On another network, use a node for that one.
