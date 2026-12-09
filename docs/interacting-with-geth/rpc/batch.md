---
title: Batch requests
description: How to make batch requests using JSON-RPC API
---

The JSON-RPC [specification](https://www.jsonrpc.org/specification#batch) outlines how clients can send multiple requests at the same time by filling the request objects in an array. This feature is implemented by Geth's API and can be used to cut network delays. Batching offers visible speed-ups specially when used for fetching larger amounts of mostly independent data objects.

Save this example as `batch.mjs` and run `node batch.mjs 100 103` with Node.js 22 or later to fetch blocks 100 through 102:

```js
async function main() {
  const endpoint = 'http://127.0.0.1:8545';
  const from = parseInt(process.argv[2]);
  const to = parseInt(process.argv[3]);

  const reqs = [];
  for (let i = from; i < to; i++) {
    reqs.push({
      method: 'eth_getBlockByNumber',
      params: [`0x${i.toString(16)}`, false],
      id: i - from,
      jsonrpc: '2.0'
    });
  }

  const res = await fetch(endpoint, {
    method: 'POST',
    body: JSON.stringify(reqs),
    headers: { 'Content-Type': 'application/json' }
  });
  if (!res.ok) {
    throw new Error(`HTTP ${res.status}`);
  }
  const data = await res.json();
  console.log(JSON.stringify(data, null, 2));
}

main().catch(err => {
  console.error(err);
  process.exitCode = 1;
});
```

These requests are independent. To fetch all transaction receipts for a range of blocks, batch one `eth_getBlockReceipts` call per block. Each call accepts a block number, hash, or tag and returns that block's receipts. In the example above, change the method to `eth_getBlockReceipts` and pass only the block number in `params`.

If you need receipts for selected transactions, you can first fetch blocks to collect the relevant transaction hashes and then batch `eth_getTransactionReceipt` requests for those hashes.

For use-cases which depend on several JSON-RPC endpoints the batching approach can get easily complicated. In that case Geth offers a [GraphQL API](/docs/interacting-with-geth/rpc/graphql) which is more suitable.
