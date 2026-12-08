#import "Module.h"
#import "Volume.h"
#include "engine.h"
#include "http.h"
#include <fcntl.h>
#include <os/log.h>
#include <unistd.h>

static NSError *posix(int e)
{
    return e ? [NSError errorWithDomain:NSPOSIXErrorDomain code:e < 0 ? -e : e userInfo:nil] : nil;
}

@interface OKDiskItem : FSItem
@property (weak, nonatomic) OKDiskVolume *volume;
@property (strong, nonatomic) NSString *path;
@property (strong, nonatomic) OKDiskItem *parent;
@property (nonatomic) FSItemID identifier;
@property (nonatomic) FSItemType type;
@property (nonatomic) okfs_handle reader, writer;
@property (nonatomic) BOOL detached;
@property (nonatomic) okfs_handle directory;
@property (nonatomic) FSDirectoryVerifier verifier;
@property (nonatomic) uint64_t scanEpoch;
@end
@implementation OKDiskItem
@end

static FSItemType itemType(const struct stat *st)
{
    return S_ISDIR(st->st_mode) ? FSItemTypeDirectory : FSItemTypeFile;
}

static FSItemAttributes *attributes(const struct stat *st, FSItemID item, FSItemID parent)
{
    FSItemAttributes *a = [FSItemAttributes new];
    a.type = itemType(st);
    a.uid = st->st_uid;
    a.gid = st->st_gid;
    a.mode = st->st_mode & 0777;
    a.linkCount = st->st_nlink;
    a.size = (uint64_t)st->st_size;
    a.allocSize = (uint64_t)st->st_blocks * 512;
    a.fileID = item;
    a.parentID = parent;
    a.accessTime = st->st_atimespec;
    a.modifyTime = st->st_mtimespec;
    a.changeTime = st->st_ctimespec;
    a.inhibitKernelOffloadedIO = YES;
    return a;
}

static NSString *childPath(NSString *directory, const char *name)
{
    NSString *leaf = [NSString stringWithUTF8String:name];
    return [directory isEqualToString:@"/"] ? [@"/" stringByAppendingString:leaf] :
        [NSString stringWithFormat:@"%@/%@", directory, leaf];
}

static int nameBytes(FSFileName *name, char component[OKFS_NAME_MAX + 1], BOOL allowDots)
{
    NSData *bytes = name.data;
    if (!bytes.length) return -EINVAL;
    if (bytes.length > OKFS_NAME_MAX) return -ENAMETOOLONG;
    memcpy(component, bytes.bytes, bytes.length);
    component[bytes.length] = 0;
    if (strlen(component) != bytes.length) return -EINVAL;
    if (allowDots && (!strcmp(component, ".") || !strcmp(component, ".."))) return 0;
    return okfs_valid_name(component) ? 0 : -EINVAL;
}

// Compare UTF-8, not Unicode canonical equivalence: the server keys paths by bytes.
static NSData *pathKey(NSString *path) { return [path dataUsingEncoding:NSUTF8StringEncoding]; }

static BOOL inSubtree(NSData *key, NSData *root)
{
    if (key.length < root.length || memcmp(key.bytes, root.bytes, root.length)) return NO;
    return key.length == root.length || ((const char *)key.bytes)[root.length] == '/';
}

@implementation OKDiskVolume {
    okfs *_engine;
    OKDiskItem *_root;
    NSMutableDictionary<NSData *, NSNumber *> *_ids;
    NSMapTable<NSData *, OKDiskItem *> *_items;
    NSMutableSet<OKDiskItem *> *_openFiles;
    NSMutableSet<OKDiskItem *> *_openScans;
    FSItemID _lastID;
    FSDirectoryVerifier _verifier;
    uint64_t _namespaceEpoch;
    BOOL _deactivated;
    FSMountOptions _mountOptions;
}

- (instancetype)initWithUUID:(NSUUID *)uuid record:(const struct okdisk_fskit_record *)r error:(int *)error
{
    self = [super initWithVolumeID:[[FSVolumeIdentifier alloc] initWithUUID:uuid]
                       volumeName:[FSFileName nameWithCString:r->volume_name]];
    if (!self) { *error = ENOMEM; return nil; }
    struct okfs_config config = {
        .host = r->host, .port = r->port, .directory_id = r->directory_id,
        .remote_root = r->remote_root, .uid = geteuid(), .gid = getegid(),
    };
    if ((*error = okfs_init(&config, &_engine))) return nil;
    _ids = [NSMutableDictionary new];
    _items = [NSMapTable strongToWeakObjectsMapTable];
    _openFiles = [NSMutableSet new];
    _openScans = [NSMutableSet new];
    _lastID = FSItemIDRootDirectory;
    _root = [OKDiskItem new];
    _root.volume = self;
    _root.path = @"/";
    _root.identifier = FSItemIDRootDirectory;
    _root.type = FSItemTypeDirectory;
    return self;
}

- (void)dealloc
{
    int rc = [self finish];
    if (rc) os_log_error(OS_LOG_DEFAULT, "OKDisk FSKit: volume destroyed without confirmed sync (errno %{public}d)", -rc);
}

// All callers hold the volume lock. Writes are HTTP write-through; fsync reports
// handle errors and drain additionally detects uncertain *namespace* mutations.
- (int)barrierKeepingDrained:(BOOL)keepDrained
{
    int rc = okfs_drain(_engine);
    if (!rc && !keepDrained && !_deactivated) rc = okfs_resume(_engine);
    return rc;
}

- (int)syncVolumeForDeactivate:(BOOL)deactivate
{
    if (!_engine) return -ENXIO;
    int first = 0;
    for (OKDiskItem *item in _openFiles) {
        if (item.writer) {
            int rc = okfs_fsync(_engine, item.writer, 0);
            if (rc && !first) first = rc;
        }
    }
    int barrier = [self barrierKeepingDrained:deactivate && !first];
    if (!first && !barrier && deactivate) _deactivated = YES;
    return first ?: barrier;
}

- (int)finish
{
    @synchronized (self) {
        if (!_engine) return 0;
        int rc = [self syncVolumeForDeactivate:YES];
        if (!rc) rc = okfs_destroy(_engine);
        if (!rc) {
            _engine = NULL;
            [_openFiles removeAllObjects];
            [_openScans removeAllObjects];
            [_ids removeAllObjects];
            [_items removeAllObjects];
        }
        return rc;
    }
}

- (OKDiskItem *)checked:(FSItem *)item
{
    if (!_engine || ![item isKindOfClass:OKDiskItem.class]) return nil;
    OKDiskItem *node = (OKDiskItem *)item;
    return node.volume == self ? node : nil;
}

- (OKDiskItem *)bound:(FSItem *)item
{
    OKDiskItem *node = [self checked:item];
    return node.detached ? nil : node;
}

- (FSItemID)identifier:(NSData *)key
{
    NSNumber *idNumber = _ids[key];
    if (idNumber) return idNumber.unsignedLongLongValue;
    // Bounded map, monotonic IDs: deleting a name never recycles a vnode ID.
    if (_ids.count >= 131072 || _lastID == UINT64_MAX) return FSItemIDInvalid;
    FSItemID result = ++_lastID;
    _ids[key] = @(result);
    return result;
}

- (OKDiskItem *)itemAtPath:(NSString *)path parent:(OKDiskItem *)parent type:(FSItemType)type
{
    NSData *key = pathKey(path);
    OKDiskItem *item = [_items objectForKey:key];
    if (item) return item.type == type ? item : nil;
    FSItemID ident = [self identifier:key];
    if (ident == FSItemIDInvalid) return nil;
    item = [OKDiskItem new];
    item.volume = self;
    item.path = path;
    item.parent = parent;
    item.identifier = ident;
    item.type = type;
    [_items setObject:item forKey:key];
    return item;
}

- (void)forgetSubtree:(NSData *)root
{
    if (!_ids[root]) return;
    for (NSData *key in _ids.allKeys) {
        if (!inSubtree(key, root)) continue;
        [_items objectForKey:key].detached = YES;
        [_items removeObjectForKey:key];
        [_ids removeObjectForKey:key];
    }
}

- (NSInteger)maximumNameLength { return OKFS_NAME_MAX; }
- (NSInteger)maximumLinkCount { return 1; }
- (BOOL)restrictsOwnershipChanges { return YES; }
- (BOOL)truncatesLongNames { return NO; }
- (FSMountOptions)requestedMountOptions { @synchronized (self) { return _mountOptions; } }
- (void)setRequestedMountOptions:(FSMountOptions)options { @synchronized (self) { _mountOptions = options; } }

- (FSVolumeSupportedCapabilities *)supportedVolumeCapabilities
{
    FSVolumeSupportedCapabilities *caps = [FSVolumeSupportedCapabilities new];
    caps.caseFormat = FSVolumeCaseFormatSensitive;
    caps.supports64BitObjectIDs = YES;
    return caps;
}

- (FSStatFSResult *)volumeStatistics
{
    FSStatFSResult *result = [[FSStatFSResult alloc] initWithFileSystemTypeName:@OKDISK_FSKIT_TYPE];
    @synchronized (self) {
        struct statvfs st;
        // FSKit's property cannot return an error. Unknown capacity must not look writable.
        if (_engine && okfs_statfs(_engine, &st) == 0) {
            result.blockSize = st.f_frsize;
            result.ioSize = st.f_bsize;
            result.totalBlocks = st.f_blocks;
            result.freeBlocks = st.f_bfree;
            result.availableBlocks = st.f_bavail;
            result.usedBlocks = st.f_blocks - MIN(st.f_blocks, st.f_bfree);
            result.totalFiles = st.f_files;
            result.freeFiles = st.f_ffree;
        } else {
            result.blockSize = 4096;
            result.ioSize = 4096;
        }
    }
    return result;
}

- (void)activateWithOptions:(FSTaskOptions *)options replyHandler:(void (^)(FSItem *, NSError *))reply
{
    @synchronized (self) {
        okfs_handle scan = 0;
        int rc = _engine ? 0 : -ENXIO;
        if (!rc && _deactivated) {
            rc = okfs_resume(_engine);
            if (!rc) _deactivated = NO;
        }
        if (!rc) rc = okfs_opendir(_engine, "/", &scan);
        if (!rc) rc = okfs_releasedir(_engine, scan);
        reply(rc ? nil : _root, posix(rc));
    }
}

- (void)deactivateWithOptions:(FSDeactivateOptions)options replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) { reply(posix([self syncVolumeForDeactivate:YES])); }
}

- (void)mountWithOptions:(FSTaskOptions *)options replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) { reply(posix(!_engine ? ENXIO : _deactivated ? EBUSY : 0)); }
}

- (void)unmountWithReplyHandler:(void (^)(void))reply
{
    @synchronized (self) {
        // This SDK signature has no NSError. Leave all state for the subsequent
        // error-bearing deactivate/unload callbacks to recheck.
        int rc = [self syncVolumeForDeactivate:NO];
        if (rc) os_log_error(OS_LOG_DEFAULT, "OKDisk FSKit: unmount sync failed (errno %{public}d)", -rc);
        reply();
    }
}

- (void)synchronizeWithFlags:(FSSyncFlags)flags replyHandler:(void (^)(NSError *))reply
{
    // There is no deferred upload; even NoWait observes the synchronous barrier.
    @synchronized (self) { reply(posix([self syncVolumeForDeactivate:NO])); }
}

- (void)lookupItemNamed:(FSFileName *)name inDirectory:(FSItem *)directory
           replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *parent = [self bound:directory];
        if (!parent || parent.type != FSItemTypeDirectory) { reply(nil, nil, posix(parent ? ENOTDIR : ESTALE)); return; }
        char component[OKFS_NAME_MAX + 1];
        int rc = nameBytes(name, component, YES);
        if (rc) { reply(nil, nil, posix(rc)); return; }
        if (!strcmp(component, ".")) { reply(parent, name, nil); return; }
        if (!strcmp(component, "..")) { reply(parent.parent ?: parent, name, nil); return; }
        NSString *path = childPath(parent.path, component);
        struct stat st;
        rc = okfs_getattr(_engine, path.UTF8String, 0, &st);
        if (rc) { reply(nil, nil, posix(rc)); return; }
        OKDiskItem *item = [self itemAtPath:path parent:parent type:itemType(&st)];
        reply(item, item ? name : nil, posix(item ? 0 : _ids[pathKey(path)] ? ESTALE : ENOSPC));
    }
}

- (void)getAttributes:(FSItemGetAttributesRequest *)wanted ofItem:(FSItem *)raw
         replyHandler:(void (^)(FSItemAttributes *, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self bound:raw];
        struct stat st;
        int rc = item ? okfs_getattr(_engine, item.path.UTF8String, item.writer ?: item.reader, &st) : -ESTALE;
        if (!rc && itemType(&st) != item.type) rc = -ESTALE;
        reply(rc ? nil : attributes(&st, item.identifier, item.parent ? item.parent.identifier : FSItemIDParentOfRoot), posix(rc));
    }
}

- (int)closeFile:(OKDiskItem *)item keepingModes:(FSVolumeOpenModes)modes
{
    int first = item.writer ? okfs_fsync(_engine, item.writer, 0) : 0;
    if (item.writer && !(modes & FSVolumeOpenModesWrite)) {
        int rc = okfs_release(_engine, item.writer); // consumes even on error
        item.writer = 0;
        if (!first) first = rc;
    }
    if (item.reader && !(modes & FSVolumeOpenModesRead)) {
        int rc = okfs_release(_engine, item.reader);
        item.reader = 0;
        if (!first) first = rc;
    }
    if (!item.reader && !item.writer) [_openFiles removeObject:item];
    return first;
}

- (int)closeScan:(OKDiskItem *)item
{
    if (!item.directory) return 0;
    int rc = okfs_releasedir(_engine, item.directory);
    item.directory = 0;
    [_openScans removeObject:item];
    return rc;
}

- (void)reclaimItem:(FSItem *)raw replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self checked:raw];
        if (!item) { reply(nil); return; }
        int rc = [self closeFile:item keepingModes:0];
        int scan = [self closeScan:item];
        // The weak namespace cache keeps the same object if live children still
        // reference it. Once released, only the stable path -> ID entry remains.
        reply(posix(rc ?: scan));
    }
}

- (void)openItem:(FSItem *)raw withModes:(FSVolumeOpenModes)modes replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self bound:raw];
        if (!item) { reply(posix(ESTALE)); return; }
        if (_deactivated) { reply(posix(EBUSY)); return; }
        if ((_mountOptions & FSMountOptionsReadOnly) && (modes & FSVolumeOpenModesWrite)) { reply(posix(EROFS)); return; }
        if (item.type == FSItemTypeDirectory) { reply(posix(modes & FSVolumeOpenModesWrite ? EISDIR : 0)); return; }
        okfs_handle rd = 0, wr = 0;
        int rc = 0;
        const char *path = item.path.UTF8String;
        if ((modes & FSVolumeOpenModesRead) && !item.reader) rc = okfs_open(_engine, path, O_RDONLY, &rd);
        if (!rc && (modes & FSVolumeOpenModesWrite) && !item.writer) rc = okfs_open(_engine, path, O_WRONLY, &wr);
        if (rc) {
            if (rd) okfs_release(_engine, rd); // just opened, never written
        } else {
            if (rd) item.reader = rd;
            if (wr) item.writer = wr;
            if (item.reader || item.writer) [_openFiles addObject:item];
        }
        reply(posix(rc));
    }
}

- (void)closeItem:(FSItem *)raw keepingModes:(FSVolumeOpenModes)modes replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self checked:raw]; // detached items still own handles
        if (!item) { reply(posix(ESTALE)); return; }
        int rc = [self closeFile:item keepingModes:modes];
        int barrier = [self barrierKeepingDrained:NO];
        reply(posix(rc ?: barrier));
    }
}

- (void)readFromFile:(FSItem *)raw offset:(off_t)offset length:(size_t)length
          intoBuffer:(FSMutableFileDataBuffer *)buffer replyHandler:(void (^)(size_t, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self bound:raw];
        if (!item || item.type != FSItemTypeFile || offset < 0 || length > buffer.length) {
            reply(0, posix(!item ? ESTALE : item.type != FSItemTypeFile ? EISDIR : EINVAL)); return;
        }
        okfs_handle h = item.reader;
        int rc = h ? 0 : okfs_open(_engine, item.path.UTF8String, O_RDONLY, &h);
        if (rc) { reply(0, posix(rc)); return; }
        ssize_t n = length ? okfs_read(_engine, h, buffer.mutableBytes, length, offset) : 0;
        rc = item.reader ? 0 : okfs_release(_engine, h);
        if (n < 0) rc = (int)n;
        reply(rc ? 0 : (size_t)n, posix(rc));
    }
}

struct pack_context {
    __unsafe_unretained OKDiskVolume *volume;
    __unsafe_unretained OKDiskItem *directory;
    __unsafe_unretained FSDirectoryEntryPacker *packer;
    BOOL wantAttributes;
    int error;
};

static int pack(void *ctx, const char *name, const struct stat *st, off_t next)
{
    struct pack_context *c = ctx;
    OKDiskItem *dir = c->directory;
    FSItemID id, parent;
    if (!strcmp(name, ".") || !strcmp(name, "..")) {
        OKDiskItem *entry = !strcmp(name, ".") ? dir : dir.parent ?: dir;
        id = entry.identifier;
        parent = entry.parent ? entry.parent.identifier : FSItemIDParentOfRoot;
    } else {
        if (!okfs_valid_name(name)) { c->error = EILSEQ; return 1; }
        NSString *path = childPath(dir.path, name);
        id = [c->volume identifier:pathKey(path)];
        if (id == FSItemIDInvalid) { c->error = ENOSPC; return 1; }
        parent = dir.identifier;
    }
    FSItemAttributes *a = c->wantAttributes ? attributes(st, id, parent) : nil;
    return ![c->packer packEntryWithName:[FSFileName nameWithCString:name] itemType:itemType(st)
                                 itemID:id nextCookie:(FSDirectoryCookie)next attributes:a];
}

- (void)enumerateDirectory:(FSItem *)raw startingAtCookie:(FSDirectoryCookie)cookie
                 verifier:(FSDirectoryVerifier)verifier providingAttributes:(FSItemGetAttributesRequest *)wanted
              usingPacker:(FSDirectoryEntryPacker *)packer
             replyHandler:(void (^)(FSDirectoryVerifier, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *dir = [self bound:raw];
        if (!dir || dir.type != FSItemTypeDirectory) { reply(verifier, posix(dir ? ENOTDIR : ESTALE)); return; }
        if (cookie == FSDirectoryCookieInitial) {
            int rc = [self closeScan:dir];
            okfs_handle dirHandle = 0;
            if (!rc) rc = okfs_opendir(_engine, dir.path.UTF8String, &dirHandle);
            if (rc) { reply(verifier, posix(rc)); return; }
            dir.directory = dirHandle;
            dir.scanEpoch = _namespaceEpoch;
            [_openScans addObject:dir];
            do { dir.verifier = ++_verifier; } while (dir.verifier == FSDirectoryVerifierInitial);
        } else if (!dir.directory || dir.scanEpoch != _namespaceEpoch || verifier != dir.verifier || cookie > INT64_MAX) {
            reply(dir.verifier, posix(ESTALE)); return;
        }
        struct pack_context c = {self, dir, packer, wanted != nil, 0};
        int rc = okfs_readdir(_engine, dir.directory, cookie == FSDirectoryCookieInitial ? 0 : (off_t)cookie, pack, &c);
        reply(dir.verifier, posix(rc ? rc : c.error));
    }
}

// Preflight values before any mutation. A composite request can still encounter
// an upstream failure between individual (independently committed) changes.
static int checkAttributes(FSItemSetAttributesRequest *a, FSItemType type, BOOL creating)
{
    if (!creating) {
        FSItemAttribute supported = FSItemAttributeSize | FSItemAttributeMode |
            FSItemAttributeAccessTime | FSItemAttributeModifyTime | FSItemAttributeUID | FSItemAttributeGID;
        // The SDK marks its two I/O capability properties valid by default;
        // neither is a mutable metadata field on a SetAttributesRequest.
        for (NSUInteger bit = 1; bit <= FSItemAttributeAddedTime; bit <<= 1) {
            if (!(supported & bit) && [a isValid:(FSItemAttribute)bit]) return -ENOTSUP;
        }
    }
    if (([a isValid:FSItemAttributeUID] && a.uid != geteuid()) ||
        ([a isValid:FSItemAttributeGID] && a.gid != getegid())) return -EPERM;
    if ([a isValid:FSItemAttributeMode] && (a.mode & (S_ISUID | S_ISGID | S_ISVTX))) return -ENOTSUP;
    if ([a isValid:FSItemAttributeSize] && (!creating || a.size)) {
        if (type != FSItemTypeFile) return -EISDIR;
        if (a.size > INT64_MAX) return -EFBIG;
    }
    struct timespec times[] = {a.accessTime, a.modifyTime};
    FSItemAttribute fields[] = {FSItemAttributeAccessTime, FSItemAttributeModifyTime};
    for (size_t i = 0; i < 2; i++) {
        if (![a isValid:fields[i]] || times[i].tv_nsec == UTIME_OMIT || times[i].tv_nsec == UTIME_NOW) continue;
        if (times[i].tv_nsec < 0 || times[i].tv_nsec >= 1000000000L) return -EINVAL;
        if (times[i].tv_sec < 0 || (uint64_t)times[i].tv_sec > UINT32_MAX) return -EOVERFLOW;
    }
    return 0;
}

- (int)applyAttributes:(FSItemSetAttributesRequest *)a path:(const char *)path
              metadata:(okfs_handle)metadata resize:(okfs_handle)resize creating:(BOOL)creating
{
    int rc = 0;
    FSItemAttribute consumed = a.consumedAttributes;
    if ([a isValid:FSItemAttributeUID]) consumed |= FSItemAttributeUID;
    if ([a isValid:FSItemAttributeGID]) consumed |= FSItemAttributeGID;
    if ([a isValid:FSItemAttributeSize]) {
        if (!creating || a.size) rc = okfs_truncate(_engine, path, resize, (off_t)a.size);
        if (!rc) consumed |= FSItemAttributeSize;
    }
    if (!rc && [a isValid:FSItemAttributeMode]) {
        if (!creating) rc = okfs_chmod(_engine, path, metadata, (mode_t)a.mode);
        if (!rc) consumed |= FSItemAttributeMode;
    }
    FSItemAttribute times = 0;
    struct timespec pair[2] = {{0, UTIME_OMIT}, {0, UTIME_OMIT}};
    if ([a isValid:FSItemAttributeAccessTime]) { times |= FSItemAttributeAccessTime; pair[0] = a.accessTime; }
    if ([a isValid:FSItemAttributeModifyTime]) { times |= FSItemAttributeModifyTime; pair[1] = a.modifyTime; }
    if (!rc && times) {
        rc = okfs_utimens(_engine, path, metadata, pair);
        if (!rc) consumed |= times;
    }
    a.consumedAttributes = consumed;
    return rc;
}

- (int)mutationStatus
{
    if (_mountOptions & FSMountOptionsReadOnly) return -EROFS;
    return _deactivated ? -EBUSY : 0;
}

- (void)setAttributes:(FSItemSetAttributesRequest *)a onItem:(FSItem *)raw
         replyHandler:(void (^)(FSItemAttributes *, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self bound:raw];
        a.consumedAttributes = 0;
        int rc = item ? [self mutationStatus] : -ESTALE;
        if (!rc) rc = checkAttributes(a, item.type, NO);
        const char *path = item.path.UTF8String;
        okfs_handle h = item.writer ?: item.reader;
        if (!rc) rc = [self applyAttributes:a path:path metadata:h resize:item.writer creating:NO];
        struct stat st;
        if (!rc) rc = okfs_getattr(_engine, path, h, &st);
        reply(rc ? nil : attributes(&st, item.identifier, item.parent ? item.parent.identifier : FSItemIDParentOfRoot), posix(rc));
    }
}

- (void)createItemNamed:(FSFileName *)name type:(FSItemType)type inDirectory:(FSItem *)raw
            attributes:(FSItemSetAttributesRequest *)a replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *dir = [self bound:raw];
        int rc = !dir ? -ESTALE : dir.type != FSItemTypeDirectory ? -ENOTDIR : [self mutationStatus];
        if (!rc && type != FSItemTypeFile && type != FSItemTypeDirectory) rc = -ENOTSUP;
        a.consumedAttributes = 0;
        if (!rc) rc = checkAttributes(a, type, YES);
        char component[OKFS_NAME_MAX + 1];
        if (!rc) rc = nameBytes(name, component, NO);
        if (rc) { reply(nil, nil, posix(rc)); return; }
        NSString *path = childPath(dir.path, component);
        NSData *key = pathKey(path);
        if ((_ids.count >= 131072 && !_ids[key]) || _lastID == UINT64_MAX) { reply(nil, nil, posix(ENOSPC)); return; }

        mode_t mode = [a isValid:FSItemAttributeMode] ? (mode_t)a.mode : (type == FSItemTypeDirectory ? 0700 : 0600);
        okfs_handle h = 0;
        rc = type == FSItemTypeDirectory ? okfs_mkdir(_engine, path.UTF8String, mode) :
            okfs_create(_engine, path.UTF8String, mode, O_WRONLY | O_EXCL, &h);
        if (rc) { reply(nil, nil, posix(rc)); return; }
        ++_namespaceEpoch;
        [self forgetSubtree:key]; // an externally removed name may still be cached
        OKDiskItem *item = [self itemAtPath:path parent:dir type:type];
        rc = [self applyAttributes:a path:path.UTF8String metadata:h resize:h creating:YES];
        if (h) {
            int synced = okfs_fsync(_engine, h, 0);
            int released = okfs_release(_engine, h);
            if (!rc) rc = synced ?: released;
        }
        // Do not roll back by deleting at a live path after a failed attribute
        // operation: the remote object may already have changed again.
        reply(rc ? nil : item, rc ? nil : name, posix(rc));
    }
}

- (void)removeItem:(FSItem *)raw named:(FSFileName *)name fromDirectory:(FSItem *)rawDir
      replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self bound:raw], *dir = [self bound:rawDir];
        int rc = !item || !dir ? -ESTALE : dir.type != FSItemTypeDirectory ? -ENOTDIR : [self mutationStatus];
        char component[OKFS_NAME_MAX + 1];
        if (!rc) rc = nameBytes(name, component, NO);
        if (!rc) {
            NSString *path = childPath(dir.path, component);
            NSData *key = pathKey(path);
            if (item.parent != dir || ![key isEqualToData:pathKey(item.path)]) rc = -ESTALE;
            else rc = item.type == FSItemTypeDirectory ? okfs_rmdir(_engine, path.UTF8String) : okfs_unlink(_engine, path.UTF8String);
            if (!rc) {
                [self forgetSubtree:key];
                ++_namespaceEpoch;
            }
        }
        reply(posix(rc));
    }
}

- (void)renameItem:(FSItem *)raw inDirectory:(FSItem *)rawFrom named:(FSFileName *)name
          toNewName:(FSFileName *)newName inDirectory:(FSItem *)rawTo overItem:(FSItem *)over
       replyHandler:(void (^)(FSFileName *, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self bound:raw], *from = [self bound:rawFrom], *to = [self bound:rawTo];
        int rc = !item || !from || !to ? -ESTALE :
            from.type != FSItemTypeDirectory || to.type != FSItemTypeDirectory ? -ENOTDIR : [self mutationStatus];
        char source[OKFS_NAME_MAX + 1], target[OKFS_NAME_MAX + 1];
        if (!rc) rc = nameBytes(name, source, NO);
        if (!rc) rc = nameBytes(newName, target, NO);
        if (rc) { reply(nil, posix(rc)); return; }
        NSString *src = childPath(from.path, source), *dst = childPath(to.path, target);
        NSData *srcKey = pathKey(src), *dstKey = pathKey(dst);
        BOOL same = [srcKey isEqualToData:dstKey];
        OKDiskItem *victim = [self bound:over];
        if (item.parent != from || ![srcKey isEqualToData:pathKey(item.path)] ||
            (over && (!victim || victim.parent != to || ![dstKey isEqualToData:pathKey(victim.path)]))) rc = -ESTALE;
        else if (!same && (inSubtree(dstKey, srcKey) || inSubtree(srcKey, dstKey))) rc = -EINVAL;
        else rc = okfs_rename(_engine, src.UTF8String, dst.UTF8String);
        if (!rc && !same) {
            [self forgetSubtree:dstKey];
            NSArray<NSData *> *oldKeys = item.type == FSItemTypeFile ? @[srcKey] : _ids.allKeys;
            for (NSData *key in oldKeys) {
                if (!inSubtree(key, srcKey)) continue;
                NSMutableData *newKey = [dstKey mutableCopy];
                [newKey appendBytes:(const char *)key.bytes + srcKey.length length:key.length - srcKey.length];
                _ids[newKey] = _ids[key];
                [_ids removeObjectForKey:key];
                OKDiskItem *moved = [_items objectForKey:key];
                if (moved) {
                    [_items removeObjectForKey:key];
                    moved.path = [[NSString alloc] initWithData:newKey encoding:NSUTF8StringEncoding];
                    [_items setObject:moved forKey:newKey];
                }
            }
            item.parent = to;
            ++_namespaceEpoch;
        }
        reply(rc ? nil : newName, posix(rc));
    }
}

- (void)writeContents:(NSData *)contents toFile:(FSItem *)raw atOffset:(off_t)offset
          replyHandler:(void (^)(size_t, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self bound:raw];
        int rc = !item ? -ESTALE : item.type != FSItemTypeFile ? -EISDIR : [self mutationStatus];
        if (!rc && (offset < 0 || contents.length > SSIZE_MAX)) rc = -EINVAL;
        if (rc || !contents.length) { reply(0, posix(rc)); return; }
        okfs_handle h = item.writer;
        if (!h) rc = okfs_open(_engine, item.path.UTF8String, O_WRONLY, &h);
        if (rc) { reply(0, posix(rc)); return; }
        ssize_t n = okfs_write(_engine, h, contents.bytes, contents.length, offset);
        if (!item.writer) {
            rc = okfs_fsync(_engine, h, 0);
            int released = okfs_release(_engine, h);
            if (!rc) rc = released;
        } else if (n >= 0 && (size_t)n < contents.length) {
            rc = okfs_fsync(_engine, h, 0); // partial commit: report count and deferred errno
        }
        reply(n < 0 ? 0 : (size_t)n, posix(n < 0 ? (int)n : rc));
    }
}

- (void)createLinkToItem:(FSItem *)i named:(FSFileName *)n inDirectory:(FSItem *)d replyHandler:(void (^)(FSFileName *, NSError *))r { r(nil, posix(ENOTSUP)); }
- (void)createSymbolicLinkNamed:(FSFileName *)n inDirectory:(FSItem *)d attributes:(FSItemSetAttributesRequest *)a linkContents:(FSFileName *)c replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))r { r(nil, nil, posix(ENOTSUP)); }
- (void)readSymbolicLink:(FSItem *)i replyHandler:(void (^)(FSFileName *, NSError *))r { r(nil, posix(EINVAL)); }
@end

static NSURL *scopedResource(FSResource *resource)
{
    if (![resource isKindOfClass:FSPathURLResource.class] || resource.revoked) return nil;
    NSURL *url = [(FSPathURLResource *)resource url];
    if (!url.isFileURL || (url.host.length && ![url.host isEqualToString:@"localhost"])) return nil;
    return [url startAccessingSecurityScopedResource] ? url : nil;
}

@implementation OKDiskFileSystem {
    OKDiskVolume *_volume;
    NSURL *_source;
    int _lease;
}

- (void)probeResource:(FSResource *)resource replyHandler:(void (^)(FSProbeResult *, NSError *))reply
{
    NSURL *url = scopedResource(resource);
    if (!url) { reply(FSProbeResult.notRecognizedProbeResult, nil); return; }
    struct okdisk_fskit_record r;
    char uuid[37];
    int fd;
    int err = okdisk_fskit_session(url.fileSystemRepresentation, 0, &fd, &r, uuid);
    if (!err) close(fd);
    [url stopAccessingSecurityScopedResource];
    if (err) { reply(FSProbeResult.notRecognizedProbeResult, nil); return; }
    NSUUID *idValue = [[NSUUID alloc] initWithUUIDString:@(uuid)];
    FSContainerIdentifier *idObject = [[FSContainerIdentifier alloc] initWithUUID:idValue];
    reply([FSProbeResult usableProbeResultWithName:@(r.volume_name) containerID:idObject], nil);
}

- (void)loadResource:(FSResource *)resource options:(FSTaskOptions *)options replyHandler:(void (^)(FSVolume *, NSError *))reply
{
    @synchronized (self) {
        if (_volume) { reply(nil, posix(EBUSY)); return; }
        NSURL *url = scopedResource(resource);
        if (!url) { reply(nil, posix(EACCES)); return; }
        struct okdisk_fskit_record r;
        char uuid[37];
        int fd;
        int rc = okdisk_fskit_session(url.fileSystemRepresentation, 1, &fd, &r, uuid);
        if (!rc) _volume = [[OKDiskVolume alloc] initWithUUID:[[NSUUID alloc] initWithUUIDString:@(uuid)] record:&r error:&rc];
        if (rc || !_volume) {
            if (fd >= 0) close(fd);
            [url stopAccessingSecurityScopedResource];
            reply(nil, posix(rc ? rc : EIO));
            return;
        }
        _source = url;
        _lease = fd;
        self.containerStatus = FSContainerStatus.ready;
        reply(_volume, nil);
    }
}

- (void)unloadResource:(FSResource *)resource options:(FSTaskOptions *)options replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) {
        if (!_volume || ![resource isKindOfClass:FSPathURLResource.class] ||
            ![_source isEqual:[(FSPathURLResource *)resource url]]) { reply(posix(EINVAL)); return; }
        int err = [_volume finish];
        if (!err) {
            _volume = nil;
            close(_lease);
            [_source stopAccessingSecurityScopedResource];
            _source = nil;
        }
        reply(posix(err));
    }
}

- (void)dealloc
{
    if (_source) {
        close(_lease);
        [_source stopAccessingSecurityScopedResource];
    }
}
@end
