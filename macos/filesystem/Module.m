#import "Module.h"
#include "session.h"
#include "engine.h"
#include "http.h"
#include <fcntl.h>
#include <unistd.h>

static NSError *posix(int e)
{
    return e ? [NSError errorWithDomain:NSPOSIXErrorDomain code:e < 0 ? -e : e userInfo:nil] : nil;
}

@interface OKDiskVolume : FSVolume <FSVolumeOperations, FSVolumeOpenCloseOperations, FSVolumeReadWriteOperations>
- (instancetype)initWithUUID:(NSUUID *)uuid record:(const struct okdisk_fskit_record *)record
                       error:(int *)error;
- (int)finish;
@end

@interface OKDiskItem : FSItem
@property (weak, nonatomic) OKDiskVolume *volume;
@property (strong, nonatomic) NSString *path;
@property (strong, nonatomic) OKDiskItem *parent;
@property (nonatomic) FSItemID identifier;
@property (nonatomic) FSItemType type;
@property (nonatomic) okfs_handle file;
@property (nonatomic) okfs_handle directory;
@property (nonatomic) FSDirectoryVerifier verifier;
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

@implementation OKDiskVolume {
    okfs *_engine;
    OKDiskItem *_root;
    NSMutableDictionary<NSData *, NSNumber *> *_ids;
    NSMapTable<NSData *, OKDiskItem *> *_items;
    FSDirectoryVerifier _verifier;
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
    _root = [OKDiskItem new];
    _root.volume = self;
    _root.path = @"/";
    _root.identifier = FSItemIDRootDirectory;
    _root.type = FSItemTypeDirectory;
    return self;
}

- (void)dealloc { [self finish]; }

- (int)finish
{
    @synchronized (self) {
        int err = _engine ? okfs_destroy(_engine) : 0;
        if (!err) _engine = NULL;
        return err;
    }
}

- (OKDiskItem *)checked:(FSItem *)item
{
    if (!_engine || ![item isKindOfClass:OKDiskItem.class]) return nil;
    OKDiskItem *node = (OKDiskItem *)item;
    return node.volume == self ? node : nil;
}

- (FSItemID)identifier:(NSData *)key
{
    NSNumber *idNumber = _ids[key];
    if (idNumber) return idNumber.unsignedLongLongValue;
    // These IDs are mount-local and bounded; they are not exported as persistent IDs.
    if (_ids.count >= 131072) return FSItemIDInvalid;
    FSItemID result = FSItemIDRootDirectory + 1 + _ids.count;
    _ids[key] = @(result);
    return result;
}

- (NSInteger)maximumNameLength { return OKFS_NAME_MAX; }
- (NSInteger)maximumLinkCount { return 1; }
- (BOOL)restrictsOwnershipChanges { return YES; }
- (BOOL)truncatesLongNames { return NO; }
- (FSMountOptions)requestedMountOptions { return FSMountOptionsReadOnly; }
- (void)setRequestedMountOptions:(FSMountOptions)unused { (void)unused; }

- (FSVolumeSupportedCapabilities *)supportedVolumeCapabilities
{
    FSVolumeSupportedCapabilities *caps = [FSVolumeSupportedCapabilities new];
    caps.caseFormat = FSVolumeCaseFormatSensitive;
    caps.supports64BitObjectIDs = YES;
    caps.supports2TBFiles = YES;
    caps.doesNotSupportSettingFilePermissions = YES;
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
        int rc = _engine ? okfs_opendir(_engine, "/", &scan) : -ENXIO;
        if (!rc) rc = okfs_releasedir(_engine, scan);
        reply(rc ? nil : _root, posix(rc));
    }
}

- (void)deactivateWithOptions:(FSDeactivateOptions)options replyHandler:(void (^)(NSError *))reply { reply(nil); }
- (void)mountWithOptions:(FSTaskOptions *)options replyHandler:(void (^)(NSError *))reply { reply(nil); }
- (void)unmountWithReplyHandler:(void (^)(void))reply { reply(); }
- (void)synchronizeWithFlags:(FSSyncFlags)flags replyHandler:(void (^)(NSError *))reply { reply(nil); }

- (void)lookupItemNamed:(FSFileName *)name inDirectory:(FSItem *)directory
           replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *parent = [self checked:directory];
        if (!parent || parent.type != FSItemTypeDirectory) { reply(nil, nil, posix(ENOTDIR)); return; }
        NSData *bytes = name.data;
        if (bytes.length > OKFS_NAME_MAX) { reply(nil, nil, posix(ENAMETOOLONG)); return; }
        char component[OKFS_NAME_MAX + 1] = {0};
        if (bytes.length) memcpy(component, bytes.bytes, bytes.length);
        if (strlen(component) != bytes.length) { reply(nil, nil, posix(EINVAL)); return; }
        if (!strcmp(component, ".")) { reply(parent, name, nil); return; }
        if (!strcmp(component, "..")) { reply(parent.parent ?: parent, name, nil); return; }
        if (!okfs_valid_name(component)) { reply(nil, nil, posix(EINVAL)); return; }
        NSString *path = childPath(parent.path, component);
        struct stat st;
        int rc = okfs_getattr(_engine, path.UTF8String, 0, &st);
        if (rc) { reply(nil, nil, posix(rc)); return; }
        NSData *key = [path dataUsingEncoding:NSUTF8StringEncoding];
        FSItemID itemID = [self identifier:key];
        if (itemID == FSItemIDInvalid) { reply(nil, nil, posix(ENOSPC)); return; }
        OKDiskItem *item = [_items objectForKey:key];
        if (item && item.type != itemType(&st)) { reply(nil, nil, posix(ESTALE)); return; }
        if (!item) {
            item = [OKDiskItem new];
            item.volume = self;
            item.path = path;
            item.parent = parent;
            item.identifier = itemID;
            item.type = itemType(&st);
            [_items setObject:item forKey:key];
        }
        reply(item, name, nil);
    }
}

- (void)getAttributes:(FSItemGetAttributesRequest *)wanted ofItem:(FSItem *)raw
         replyHandler:(void (^)(FSItemAttributes *, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self checked:raw];
        struct stat st;
        int rc = item ? okfs_getattr(_engine, item.path.UTF8String, item.file, &st) : -ESTALE;
        if (!rc && itemType(&st) != item.type) rc = -ESTALE;
        reply(rc ? nil : attributes(&st, item.identifier, item.parent ? item.parent.identifier : FSItemIDParentOfRoot), posix(rc));
    }
}

- (int)closeFile:(OKDiskItem *)item
{
    okfs_handle h = item.file;
    item.file = 0;
    return h ? okfs_release(_engine, h) : 0;
}

- (void)reclaimItem:(FSItem *)raw replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self checked:raw];
        if (!item) { reply(nil); return; }
        int rc = [self closeFile:item];
        if (item.directory) {
            int released = okfs_releasedir(_engine, item.directory);
            item.directory = 0;
            if (!rc) rc = released;
        }
        NSData *key = [item.path dataUsingEncoding:NSUTF8StringEncoding];
        if ([_items objectForKey:key] == item) [_items removeObjectForKey:key];
        reply(posix(rc));
    }
}

- (void)openItem:(FSItem *)raw withModes:(FSVolumeOpenModes)modes replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self checked:raw];
        if (!item || modes & FSVolumeOpenModesWrite) { reply(posix(item ? EROFS : ESTALE)); return; }
        int rc = 0;
        if (item.type == FSItemTypeFile && !item.file) {
            okfs_handle h = 0;
            rc = okfs_open(_engine, item.path.UTF8String, O_RDONLY, &h);
            if (!rc) item.file = h;
        }
        reply(posix(rc));
    }
}

- (void)closeItem:(FSItem *)raw keepingModes:(FSVolumeOpenModes)modes replyHandler:(void (^)(NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self checked:raw];
        reply(posix(item && !modes ? [self closeFile:item] : 0));
    }
}

- (void)readFromFile:(FSItem *)raw offset:(off_t)offset length:(size_t)length
          intoBuffer:(FSMutableFileDataBuffer *)buffer replyHandler:(void (^)(size_t, NSError *))reply
{
    @synchronized (self) {
        OKDiskItem *item = [self checked:raw];
        if (!item || item.type != FSItemTypeFile || offset < 0 || length > buffer.length) {
            reply(0, posix(!item ? ESTALE : item.type != FSItemTypeFile ? EISDIR : EINVAL)); return;
        }
        okfs_handle h = item.file;
        int rc = h ? 0 : okfs_open(_engine, item.path.UTF8String, O_RDONLY, &h);
        if (rc) { reply(0, posix(rc)); return; }
        ssize_t n = length ? okfs_read(_engine, h, buffer.mutableBytes, length, offset) : 0;
        rc = item.file ? 0 : okfs_release(_engine, h);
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
        id = [c->volume identifier:[path dataUsingEncoding:NSUTF8StringEncoding]];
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
        OKDiskItem *dir = [self checked:raw];
        if (!dir || dir.type != FSItemTypeDirectory) { reply(verifier, posix(ENOTDIR)); return; }
        if (cookie == FSDirectoryCookieInitial) {
            if (dir.directory) okfs_releasedir(_engine, dir.directory);
            okfs_handle dirHandle = 0;
            int rc = okfs_opendir(_engine, dir.path.UTF8String, &dirHandle);
            dir.directory = dirHandle;
            if (rc) { reply(verifier, posix(rc)); return; }
            do { dir.verifier = ++_verifier; } while (dir.verifier == FSDirectoryVerifierInitial);
        } else if (!dir.directory || verifier != dir.verifier || cookie > INT64_MAX) {
            reply(dir.verifier, posix(ESTALE)); return;
        }
        struct pack_context c = {self, dir, packer, wanted != nil, 0};
        int rc = okfs_readdir(_engine, dir.directory, cookie == FSDirectoryCookieInitial ? 0 : (off_t)cookie, pack, &c);
        reply(dir.verifier, posix(rc ? rc : c.error));
    }
}

// The source-owned prototype deliberately makes no changes to the server.
- (void)setAttributes:(FSItemSetAttributesRequest *)a onItem:(FSItem *)i replyHandler:(void (^)(FSItemAttributes *, NSError *))r { r(nil, posix(EROFS)); }
- (void)createItemNamed:(FSFileName *)n type:(FSItemType)t inDirectory:(FSItem *)d attributes:(FSItemSetAttributesRequest *)a replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))r { r(nil, nil, posix(EROFS)); }
- (void)removeItem:(FSItem *)i named:(FSFileName *)n fromDirectory:(FSItem *)d replyHandler:(void (^)(NSError *))r { r(posix(EROFS)); }
- (void)renameItem:(FSItem *)i inDirectory:(FSItem *)d named:(FSFileName *)n toNewName:(FSFileName *)nn inDirectory:(FSItem *)dd overItem:(FSItem *)o replyHandler:(void (^)(FSFileName *, NSError *))r { r(nil, posix(EROFS)); }
- (void)writeContents:(NSData *)c toFile:(FSItem *)i atOffset:(off_t)o replyHandler:(void (^)(size_t, NSError *))r { r(0, posix(EROFS)); }
- (void)createLinkToItem:(FSItem *)i named:(FSFileName *)n inDirectory:(FSItem *)d replyHandler:(void (^)(FSFileName *, NSError *))r { r(nil, posix(EROFS)); }
- (void)createSymbolicLinkNamed:(FSFileName *)n inDirectory:(FSItem *)d attributes:(FSItemSetAttributesRequest *)a linkContents:(FSFileName *)c replyHandler:(void (^)(FSItem *, FSFileName *, NSError *))r { r(nil, nil, posix(EROFS)); }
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
