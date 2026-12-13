tolk 1.5

const ERR_EMPTY_BAG = 400;
const ERR_UNAUTHORIZED = 401;
const ERR_NOT_FOUND = 404;
const ERR_NO_PREVIOUS = 409;
const ERR_UNKNOWN_OP = 0xFFFF;

// Bounded per-domain ring buffer caps on-chain storage rent to O(1) cells per domain.
const MAX_HISTORY_ENTRIES: uint32 = 8;

struct ReleaseEntry {
    releaseIndex: uint32
    bagId: uint256
    updatedAt: uint64
}

struct DomainRecord {
    activeBagId: uint256
    previousBagId: uint256
    releaseCount: uint32
    updatedAt: uint64
    history: map<uint32, ReleaseEntry>
}

struct Storage {
    owner: address
    domains: map<uint256, Cell<DomainRecord>>
}

fun Storage.load(): Storage {
    return Storage.fromCell(contract.getData());
}

fun Storage.save(self) {
    contract.setData(self.toCell());
}

// Opcodes match internal/dns/dns.go.
struct (0x50475201) DeployRelease {
    queryId: uint64
    domainHash: uint256
    bagId: uint256
}

struct (0x50475202) RollbackRelease {
    queryId: uint64
    domainHash: uint256
    targetBagId: uint256
}

struct (0x50475203) TransferOwnership {
    queryId: uint64
    newOwner: address
}

type AllowedMessage =
    | DeployRelease
    | RollbackRelease
    | TransferOwnership;

contract PagesRegistry {
    storage: Storage
    incomingMessages: AllowedMessage
}

fun onInternalMessage(in: InMessage) {
    if (in.body.isEmpty()) {
        return;
    }

    val msg = lazy AllowedMessage.fromSlice(in.body);
    match (msg) {
        DeployRelease => {
            var st = lazy Storage.load();
            assert (in.senderAddress == st.owner) throw ERR_UNAUTHORIZED;
            assert (msg.bagId != 0) throw ERR_EMPTY_BAG;

            val nowTs = blockchain.now() as uint64;
            val existing = st.domains.get(msg.domainHash);
            var rec: DomainRecord = existing.isFound
                ? existing.loadValue().load()
                : {
                    activeBagId: 0,
                    previousBagId: 0,
                    releaseCount: 0,
                    updatedAt: 0,
                    history: createEmptyMap(),
                };

            val slot = rec.releaseCount % MAX_HISTORY_ENTRIES;
            rec.previousBagId = rec.activeBagId;
            rec.activeBagId = msg.bagId;
            rec.history.set(slot, {
                releaseIndex: rec.releaseCount,
                bagId: msg.bagId,
                updatedAt: nowTs,
            });
            rec.releaseCount += 1;
            rec.updatedAt = nowTs;

            st.domains.set(msg.domainHash, rec.toCell());
            st.save();
        }
        RollbackRelease => {
            var st = lazy Storage.load();
            assert (in.senderAddress == st.owner) throw ERR_UNAUTHORIZED;

            val existing = st.domains.get(msg.domainHash);
            assert (existing.isFound) throw ERR_NOT_FOUND;

            var rec = existing.loadValue().load();
            val targetBag = msg.targetBagId != 0 ? msg.targetBagId : rec.previousBagId;
            assert (targetBag != 0) throw ERR_NO_PREVIOUS;

            val nowTs = blockchain.now() as uint64;
            val slot = rec.releaseCount % MAX_HISTORY_ENTRIES;
            rec.previousBagId = rec.activeBagId;
            rec.activeBagId = targetBag;
            rec.history.set(slot, {
                releaseIndex: rec.releaseCount,
                bagId: targetBag,
                updatedAt: nowTs,
            });
            rec.releaseCount += 1;
            rec.updatedAt = nowTs;

            st.domains.set(msg.domainHash, rec.toCell());
            st.save();
        }
        TransferOwnership => {
            var st = lazy Storage.load();
            assert (in.senderAddress == st.owner) throw ERR_UNAUTHORIZED;

            st.owner = msg.newOwner;
            st.save();
        }
        else => {
            throw ERR_UNKNOWN_OP;
        }
    }
}

get fun getCurrentRelease(domainHash: uint256): (uint256, uint256, uint32, uint64) {
    val st = lazy Storage.load();
    val existing = st.domains.get(domainHash);
    if (!existing.isFound) {
        return (0, 0, 0, 0);
    }
    val rec = existing.loadValue().load();
    return (rec.activeBagId, rec.previousBagId, rec.releaseCount, rec.updatedAt);
}

// TVM bools: -1 = found, 0 = not found (or evicted from the 8-slot ring buffer).
get fun getReleaseByIndex(domainHash: uint256, index: uint32): (int, uint256, uint64) {
    val st = lazy Storage.load();
    val existing = st.domains.get(domainHash);
    if (!existing.isFound) {
        return (0, 0, 0);
    }
    val rec = existing.loadValue().load();
    val slot = index % MAX_HISTORY_ENTRIES;
    val entry = rec.history.get(slot);
    if (!entry.isFound) {
        return (0, 0, 0);
    }
    val rel = entry.loadValue();
    if (rel.releaseIndex != index) {
        return (0, 0, 0);
    }
    return (-1, rel.bagId, rel.updatedAt);
}

get fun getMaxHistoryEntries(): uint32 {
    return MAX_HISTORY_ENTRIES;
}

get fun getOwner(): address {
    val st = lazy Storage.load();
    return st.owner;
}
