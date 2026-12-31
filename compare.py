"""Ask the prototype and a normal node on the same network the same things and compare every field."""
import collections, json, sys, time, urllib.request
MINE, NODE = sys.argv[1], sys.argv[2]
def rpc(url, method, params):
    body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode()
    req = urllib.request.Request(url, body, {"Content-Type": "application/json", "User-Agent": "curl/8"})
    start = time.time()
    with urllib.request.urlopen(req, timeout=60) as r:
        return json.load(r), r.headers.get("X-Shinzo-Source"), time.time() - start
chains = [rpc(url, "eth_chainId", [])[0]["result"] for url in (MINE, NODE)]
if chains[0] != chains[1]:
    sys.exit("different chains: shinzo %s, node %s" % tuple(chains))
head = int(rpc(MINE, "eth_blockNumber", [])[0]["result"], 16)
print("head: shinzo", head, "node", int(rpc(NODE, "eth_blockNumber", [])[0]["result"], 16))
TRANSFER = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
end = head - 5
old = head - 900
# Token addresses differ per network, so use the busiest contracts in a recent block.
recent = rpc(NODE, "eth_getLogs", [{"fromBlock": hex(end), "toBlock": hex(end)}])[0]["result"]
busiest = [a for a, _ in collections.Counter(log["address"] for log in recent).most_common(2)]
if not busiest:
    sys.exit("block %d has no logs to compare, try again" % end)
cases = {
    "1 block, everything": {"fromBlock": hex(end), "toBlock": hex(end)},
    "10 blocks, busiest contract's transfers": {"fromBlock": hex(end - 9), "toBlock": hex(end), "address": busiest[0], "topics": [TRANSFER]},
    "5 older blocks, busiest contracts": {"fromBlock": hex(old), "toBlock": hex(old + 4), "address": busiest},
}
bad = 0
for name, f in cases.items():
    mine, source, took = rpc(MINE, "eth_getLogs", [f])
    node, _, node_took = rpc(NODE, "eth_getLogs", [f])
    a, b = mine.get("result"), node.get("result")
    same = a is not None and a == b
    bad += not same
    print("SAME" if same else "DIFFERENT", name, "| logs", len(a or []), len(b or []), "| source", source, "| %.1fs vs %.1fs" % (took, node_took))
    if not same:
        print("  ", mine.get("error"), node.get("error"))
        for x, y in zip(a or [], b or []):
            if x != y:
                print("  ", {k: (x.get(k), y.get(k)) for k in x.keys() | y.keys() if x.get(k) != y.get(k)})
                break
sys.exit(bad > 0)
