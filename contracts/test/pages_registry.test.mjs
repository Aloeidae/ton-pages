import test from 'node:test';
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { runTolkCompiler } from '@ton/tolk-js';
import { beginCell, Cell, contractAddress, Dictionary, toNano } from '@ton/core';
import { Blockchain } from '@ton/sandbox';

const OP_DEPLOY_RELEASE = 0x50475201;
const OP_ROLLBACK_RELEASE = 0x50475202;
const OP_TRANSFER_OWNERSHIP = 0x50475203;

const ERR_EMPTY_BAG = 400;
const ERR_UNAUTHORIZED = 401;

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const CONTRACT_PATH = path.resolve(__dirname, '..', 'pages_registry.tolk');

let compiledCode;

function sha256Uint256(str) {
  const digest = crypto.createHash('sha256').update(str).digest('hex');
  return BigInt('0x' + digest);
}

function bagIdFor(n) {
  return sha256Uint256(`bag-${n}`);
}

function buildInitData(ownerAddress) {
  return beginCell()
    .storeAddress(ownerAddress)
    .storeBit(0)
    .endCell();
}

function buildDeployReleaseBody(queryId, domainHash, bagId) {
  return beginCell()
    .storeUint(OP_DEPLOY_RELEASE, 32)
    .storeUint(queryId, 64)
    .storeUint(domainHash, 256)
    .storeUint(bagId, 256)
    .endCell();
}

function buildRollbackBody(queryId, domainHash, targetBagId) {
  return beginCell()
    .storeUint(OP_ROLLBACK_RELEASE, 32)
    .storeUint(queryId, 64)
    .storeUint(domainHash, 256)
    .storeUint(targetBagId, 256)
    .endCell();
}

function buildTransferOwnershipBody(queryId, newOwnerAddress) {
  return beginCell()
    .storeUint(OP_TRANSFER_OWNERSHIP, 32)
    .storeUint(queryId, 64)
    .storeAddress(newOwnerAddress)
    .endCell();
}

class PagesRegistryContract {
  constructor(address, init) {
    this.address = address;
    this.init = init;
  }

  static create(code, ownerAddress) {
    const data = buildInitData(ownerAddress);
    const init = { code, data };
    return new PagesRegistryContract(contractAddress(0, init), init);
  }

  async sendDeploy(provider, via, value = toNano('0.1')) {
    await provider.internal(via, { value, body: beginCell().endCell() });
  }

  async sendDeployRelease(provider, via, queryId, domainHash, bagId, value = toNano('0.05')) {
    return provider.internal(via, {
      value,
      body: buildDeployReleaseBody(queryId, domainHash, bagId),
    });
  }

  async sendRollback(provider, via, queryId, domainHash, targetBagId, value = toNano('0.05')) {
    return provider.internal(via, {
      value,
      body: buildRollbackBody(queryId, domainHash, targetBagId),
    });
  }

  async sendTransferOwnership(provider, via, queryId, newOwner, value = toNano('0.05')) {
    return provider.internal(via, {
      value,
      body: buildTransferOwnershipBody(queryId, newOwner),
    });
  }

  async getCurrentRelease(provider, domainHash) {
    const { stack } = await provider.get('getCurrentRelease', [
      { type: 'int', value: domainHash },
    ]);
    return {
      activeBagId: stack.readBigNumber(),
      previousBagId: stack.readBigNumber(),
      releaseCount: stack.readBigNumber(),
      updatedAt: stack.readBigNumber(),
    };
  }

  async getReleaseByIndex(provider, domainHash, index) {
    const { stack } = await provider.get('getReleaseByIndex', [
      { type: 'int', value: domainHash },
      { type: 'int', value: BigInt(index) },
    ]);
    return {
      found: stack.readBigNumber(),
      bagId: stack.readBigNumber(),
      updatedAt: stack.readBigNumber(),
    };
  }

  async getMaxHistoryEntries(provider) {
    const { stack } = await provider.get('getMaxHistoryEntries', []);
    return stack.readBigNumber();
  }

  async getOwner(provider) {
    const { stack } = await provider.get('getOwner', []);
    return stack.readAddress();
  }
}

async function compileRegistry() {
  if (compiledCode) {
    return compiledCode;
  }
  const source = fs.readFileSync(CONTRACT_PATH, 'utf8');
  const res = await runTolkCompiler({
    entrypointFileName: 'pages_registry.tolk',
    fsReadCallback: (name) => {
      if (name === 'pages_registry.tolk') {
        return source;
      }
      throw new Error(`unexpected include: ${name}`);
    },
  });
  assert.equal(res.status, 'ok', `Tolk compilation failed: ${res.message ?? ''}`);
  compiledCode = Cell.fromBase64(res.codeBoc64);
  return compiledCode;
}

async function setup() {
  const code = await compileRegistry();
  const blockchain = await Blockchain.create();
  blockchain.now = 1_700_000_000;
  const owner = await blockchain.treasury('owner');
  const other = await blockchain.treasury('other');
  const registry = blockchain.openContract(PagesRegistryContract.create(code, owner.address));
  await registry.sendDeploy(owner.getSender());
  return { blockchain, owner, other, registry };
}

function assertTxExitCode(result, toAddress, expectedCode) {
  const tx = result.transactions.find(
    (t) => t.inMessage?.info.type === 'internal' && t.inMessage.info.dest.equals(toAddress),
  );
  assert.ok(tx, 'expected transaction targeting PagesRegistry');
  assert.equal(tx.description.type, 'generic');
  assert.equal(tx.description.computePhase.type, 'vm');
  assert.equal(tx.description.computePhase.exitCode, expectedCode);
}

test('compiles pages_registry.tolk and exposes owner and ring buffer size', async () => {
  const { owner, registry } = await setup();
  assert.equal(await registry.getMaxHistoryEntries(), 8n);
  assert.ok((await registry.getOwner()).equals(owner.address));
});

test('DeployRelease updates activeBagId, previousBagId, releaseCount, and updatedAt', async () => {
  const { blockchain, owner, registry } = await setup();
  const domainHash = sha256Uint256('myapp.ton');
  const bag1 = bagIdFor(1);
  const bag2 = bagIdFor(2);

  blockchain.now = 1_700_001_000;
  const r1 = await registry.sendDeployRelease(owner.getSender(), 1n, domainHash, bag1);
  assertTxExitCode(r1, registry.address, 0);

  const cur1 = await registry.getCurrentRelease(domainHash);
  assert.equal(cur1.activeBagId, bag1);
  assert.equal(cur1.previousBagId, 0n);
  assert.equal(cur1.releaseCount, 1n);
  assert.equal(cur1.updatedAt, 1_700_001_000n);

  blockchain.now = 1_700_002_000;
  const r2 = await registry.sendDeployRelease(owner.getSender(), 2n, domainHash, bag2);
  assertTxExitCode(r2, registry.address, 0);

  const cur2 = await registry.getCurrentRelease(domainHash);
  assert.equal(cur2.activeBagId, bag2);
  assert.equal(cur2.previousBagId, bag1);
  assert.equal(cur2.releaseCount, 2n);
  assert.equal(cur2.updatedAt, 1_700_002_000n);
});

test('8-slot ring buffer retains indices 2..9 and evicts 0..1 with bounded storage', async () => {
  const { blockchain, owner, registry } = await setup();
  const domainHash = sha256Uint256('ring.ton');
  const bags = [];

  for (let i = 0; i < 10; i++) {
    const bagId = bagIdFor(100 + i);
    bags.push(bagId);
    blockchain.now = 1_700_010_000 + i * 60;
    const res = await registry.sendDeployRelease(owner.getSender(), BigInt(i + 1), domainHash, bagId);
    assertTxExitCode(res, registry.address, 0);
  }

  const cur = await registry.getCurrentRelease(domainHash);
  assert.equal(cur.activeBagId, bags[9]);
  assert.equal(cur.previousBagId, bags[8]);
  assert.equal(cur.releaseCount, 10n);

  for (let evicted = 0; evicted < 2; evicted++) {
    const entry = await registry.getReleaseByIndex(domainHash, evicted);
    assert.equal(entry.found, 0n, `index ${evicted} should be evicted`);
    assert.equal(entry.bagId, 0n);
    assert.equal(entry.updatedAt, 0n);
  }

  for (let kept = 2; kept < 10; kept++) {
    const entry = await registry.getReleaseByIndex(domainHash, kept);
    assert.equal(entry.found, -1n, `index ${kept} should be present`);
    assert.equal(entry.bagId, bags[kept]);
    assert.equal(entry.updatedAt, BigInt(1_700_010_000 + kept * 60));
  }

  // Inspect raw contract state to confirm the history dict stays bounded at 8 entries.
  const contractState = await blockchain.getContract(registry.address);
  assert.equal(contractState.accountState?.type, 'active');
  const rootSlice = contractState.accountState.state.data.beginParse();
  rootSlice.loadAddress();
  const domainsDict = rootSlice.loadDict(Dictionary.Keys.BigUint(256), Dictionary.Values.Cell());
  const recCell = domainsDict.get(domainHash);
  assert.ok(recCell, 'domain record cell should exist');
  const recSlice = recCell.beginParse();
  recSlice.loadUintBig(256); // activeBagId
  recSlice.loadUintBig(256); // previousBagId
  recSlice.loadUint(32);     // releaseCount
  recSlice.loadUintBig(64);  // updatedAt
  const historyDict = recSlice.loadDict(Dictionary.Keys.Uint(32), Dictionary.Values.BitString(352));
  assert.equal(historyDict.size, 8);
});

test('RollbackRelease supports explicit targetBagId and targetBagId == 0 fallback', async () => {
  const { blockchain, owner, registry } = await setup();
  const domainHash = sha256Uint256('rollback.ton');
  const bag1 = bagIdFor(11);
  const bag2 = bagIdFor(12);
  const bag3 = bagIdFor(13);

  await registry.sendDeployRelease(owner.getSender(), 1n, domainHash, bag1);
  await registry.sendDeployRelease(owner.getSender(), 2n, domainHash, bag2);
  await registry.sendDeployRelease(owner.getSender(), 3n, domainHash, bag3);

  blockchain.now = 1_700_020_000;
  const rbExplicit = await registry.sendRollback(owner.getSender(), 4n, domainHash, bag1);
  assertTxExitCode(rbExplicit, registry.address, 0);

  const afterExplicit = await registry.getCurrentRelease(domainHash);
  assert.equal(afterExplicit.activeBagId, bag1);
  assert.equal(afterExplicit.previousBagId, bag3);
  assert.equal(afterExplicit.releaseCount, 4n);

  blockchain.now = 1_700_020_100;
  const rbDefault = await registry.sendRollback(owner.getSender(), 5n, domainHash, 0n);
  assertTxExitCode(rbDefault, registry.address, 0);

  const afterDefault = await registry.getCurrentRelease(domainHash);
  assert.equal(afterDefault.activeBagId, bag3);
  assert.equal(afterDefault.previousBagId, bag1);
  assert.equal(afterDefault.releaseCount, 5n);
});

test('TransferOwnership rotates owner and rejects old owner with 401', async () => {
  const { owner, other, registry } = await setup();
  const domainHash = sha256Uint256('owned.ton');

  const xfer = await registry.sendTransferOwnership(owner.getSender(), 1n, other.address);
  assertTxExitCode(xfer, registry.address, 0);
  assert.ok((await registry.getOwner()).equals(other.address));

  const oldOwnerAttempt = await registry.sendDeployRelease(owner.getSender(), 2n, domainHash, bagIdFor(21));
  assertTxExitCode(oldOwnerAttempt, registry.address, ERR_UNAUTHORIZED);

  const newOwnerAttempt = await registry.sendDeployRelease(other.getSender(), 3n, domainHash, bagIdFor(22));
  assertTxExitCode(newOwnerAttempt, registry.address, 0);
  const cur = await registry.getCurrentRelease(domainHash);
  assert.equal(cur.activeBagId, bagIdFor(22));
});

test('rejects unauthorized sender with 401 and empty bagId with 400', async () => {
  const { owner, other, registry } = await setup();
  const domainHash = sha256Uint256('auth.ton');

  const unauthDeploy = await registry.sendDeployRelease(other.getSender(), 1n, domainHash, bagIdFor(31));
  assertTxExitCode(unauthDeploy, registry.address, ERR_UNAUTHORIZED);

  const unauthRollback = await registry.sendRollback(other.getSender(), 2n, domainHash, bagIdFor(31));
  assertTxExitCode(unauthRollback, registry.address, ERR_UNAUTHORIZED);

  const unauthTransfer = await registry.sendTransferOwnership(other.getSender(), 3n, other.address);
  assertTxExitCode(unauthTransfer, registry.address, ERR_UNAUTHORIZED);

  const emptyBag = await registry.sendDeployRelease(owner.getSender(), 4n, domainHash, 0n);
  assertTxExitCode(emptyBag, registry.address, ERR_EMPTY_BAG);
});
