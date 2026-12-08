#import "Volume.h"
#include <stdio.h>
#include <unistd.h>

#define CHECK(x) do { if (!(x)) { fprintf(stderr, "line %d: %s\n", __LINE__, #x); abort(); } } while (0)

static void expect(NSError *error, int code)
{
    if (!(code ? [error.domain isEqualToString:NSPOSIXErrorDomain] && error.code == code : !error)) {
        NSLog(@"Expected errno %d, got %@", code, error);
        abort();
    }
}

static FSFileName *name(const char *n) { return [FSFileName nameWithCString:n]; }
static FSItem *lookup(OKDiskVolume *v, FSItem *parent, const char *n, int code)
{
    __block FSItem *result;
    __block BOOL called = NO;
    [v lookupItemNamed:name(n) inDirectory:parent replyHandler:^(FSItem *item, FSFileName *actual, NSError *e) {
        CHECK(!called); called = YES;
        expect(e, code); CHECK(code ? !item && !actual : item && [actual.data isEqualToData:name(n).data]);
        result = item;
    }];
    CHECK(called);
    return result;
}

static FSItemAttributes *attrs(OKDiskVolume *v, FSItem *item, int code)
{
    __block FSItemAttributes *result;
    __block BOOL called = NO;
    [v getAttributes:[FSItemGetAttributesRequest new] ofItem:item replyHandler:^(FSItemAttributes *a, NSError *e) {
        CHECK(!called); called = YES; expect(e, code); CHECK(code ? !a : !!a); result = a;
    }];
    CHECK(called);
    return result;
}

static FSItem *create(OKDiskVolume *v, FSItem *dir, const char *n, FSItemType type, int code)
{
    FSItemSetAttributesRequest *request = [FSItemSetAttributesRequest new];
    request.mode = type == FSItemTypeDirectory ? 0700 : 0600;
    request.uid = geteuid();
    __block FSItem *result;
    __block BOOL called = NO;
    [v createItemNamed:name(n) type:type inDirectory:dir attributes:request
         replyHandler:^(FSItem *item, FSFileName *actual, NSError *e) {
        CHECK(!called); called = YES;
        expect(e, code); CHECK(code ? !item && !actual : item && [actual.data isEqualToData:name(n).data]);
        result = item;
    }];
    CHECK(called);
    if (!code) CHECK([request wasAttributeConsumed:FSItemAttributeMode] && [request wasAttributeConsumed:FSItemAttributeUID]);
    return result;
}

// A single synchronous reply, including all error paths exercised by the test.
#define ERROR_REPLY(code) ^(NSError *e) { CHECK(!called); called = YES; expect(e, code); }
#define CALL(code, ...) do { __block BOOL called = NO; __VA_ARGS__; CHECK(called); } while (0)

static void put(OKDiskVolume *v, FSItem *item, const void *bytes, size_t n, off_t off, int code)
{
    __block BOOL called = NO;
    [v writeContents:[NSData dataWithBytes:bytes length:n] toFile:item atOffset:off replyHandler:^(size_t written, NSError *e) {
        CHECK(!called); called = YES; expect(e, code); CHECK(written == (code ? 0 : n));
    }];
    CHECK(called);
}

static void move(OKDiskVolume *v, FSItem *item, FSItem *from, const char *old,
                 FSItem *to, const char *new, FSItem *over)
{
    __block BOOL called = NO;
    [v renameItem:item inDirectory:from named:name(old) toNewName:name(new) inDirectory:to overItem:over
       replyHandler:^(FSFileName *actual, NSError *e) {
        CHECK(!called); called = YES; expect(e, 0); CHECK([actual.data isEqualToData:name(new).data]);
    }];
    CHECK(called);
}

static FSItem *activate(OKDiskVolume *v)
{
    __block FSItem *root;
    // These callbacks do not use task options; FSKit does not provide a public initializer.
    FSTaskOptions *unused = (FSTaskOptions *)[NSObject new];
    [v activateWithOptions:unused replyHandler:^(FSItem *item, NSError *e) { expect(e, 0); CHECK(item && !root); root = item; }];
    CHECK(root);
    CALL(0, [v mountWithOptions:unused replyHandler:ERROR_REPLY(0)]);
    return root;
}

static void stage(const char *label)
{
    puts(label); fflush(stdout);
    char line[16];
    CHECK(fgets(line, sizeof(line), stdin) && !strcmp(line, "go\n"));
}

static void exercise(OKDiskVolume *v)
{
    FSItem *root = activate(v);
    CHECK(v.requestedMountOptions == 0);
    CHECK(!v.supportedVolumeCapabilities.doesNotSupportSettingFilePermissions);
    v.requestedMountOptions = FSMountOptionsReadOnly;
    create(v, root, "readonly", FSItemTypeFile, EROFS);
    v.requestedMountOptions = 0;
    FSItem *folder = create(v, root, "from", FSItemTypeDirectory, 0);
    FSItem *f = create(v, folder, "file", FSItemTypeFile, 0);
    create(v, folder, "file", FSItemTypeFile, EEXIST);
    FSItemID fileID = attrs(v, f, 0).fileID;
    FSItemID folderID = attrs(v, folder, 0).fileID;
    CALL(0, [v openItem:f withModes:FSVolumeOpenModesRead replyHandler:ERROR_REPLY(0)]);
    CALL(0, [v openItem:f withModes:FSVolumeOpenModesWrite replyHandler:ERROR_REPLY(0)]);
    put(v, f, "abc", 3, 0, 0);
    const unsigned char tail[] = {0xff, 0x00};
    put(v, f, tail, sizeof(tail), 5, 0);
    put(v, f, "XY", 2, 1, 0);
    put(v, f, "x", 1, -1, EINVAL);
    CALL(0, [v synchronizeWithFlags:FSSyncFlagsWait replyHandler:ERROR_REPLY(0)]);
    CALL(0, [v closeItem:f keepingModes:FSVolumeOpenModesRead replyHandler:ERROR_REPLY(0)]);
    stage("written");

    FSItem *victim = create(v, root, "replacement", FSItemTypeFile, 0);
    put(v, victim, "old", 3, 0, 0); // transient writer path
    CALL(0, [v openItem:victim withModes:FSVolumeOpenModesRead replyHandler:ERROR_REPLY(0)]);
    move(v, f, folder, "file", root, "replacement", victim);
    CHECK(lookup(v, root, "replacement", 0) == f && attrs(v, f, 0).fileID == fileID);
    CHECK(attrs(v, f, 0).parentID == FSItemIDRootDirectory);
    lookup(v, folder, "file", ENOENT);
    attrs(v, victim, ESTALE);
    CALL(0, [v closeItem:victim keepingModes:0 replyHandler:ERROR_REPLY(0)]);
    CALL(0, [v reclaimItem:victim replyHandler:ERROR_REPLY(0)]);
    move(v, f, root, "replacement", folder, "nested", nil);
    move(v, folder, root, "from", root, "moved", nil);
    CHECK(lookup(v, root, "moved", 0) == folder && attrs(v, folder, 0).fileID == folderID);
    CHECK(lookup(v, folder, "nested", 0) == f && attrs(v, f, 0).fileID == fileID);
    CHECK(attrs(v, f, 0).parentID == folderID);
    stage("renamed");

    FSItemSetAttributesRequest *set = [FSItemSetAttributesRequest new];
    set.size = 4;
    set.mode = 0400;
    set.modifyTime = (struct timespec){1700000000, 123456};
    __block BOOL called = NO;
    [v setAttributes:set onItem:f replyHandler:^(FSItemAttributes *a, NSError *e) {
        CHECK(!called); called = YES; expect(e, 0);
        CHECK(a.fileID == fileID && a.size == 4 && a.mode == 0400);
        CHECK(a.modifyTime.tv_sec == 1700000000 && a.modifyTime.tv_nsec == 123456);
        CHECK([set wasAttributeConsumed:FSItemAttributeSize] && [set wasAttributeConsumed:FSItemAttributeMode] &&
              [set wasAttributeConsumed:FSItemAttributeModifyTime]);
    }];
    CHECK(called);
    CALL(EACCES, [v openItem:f withModes:FSVolumeOpenModesWrite replyHandler:ERROR_REPLY(EACCES)]);
    CALL(0, [v closeItem:f keepingModes:0 replyHandler:ERROR_REPLY(0)]);
    CALL(0, [v reclaimItem:f replyHandler:ERROR_REPLY(0)]);
    stage("truncated");

    CALL(ENOTEMPTY, [v removeItem:folder named:name("moved") fromDirectory:root replyHandler:ERROR_REPLY(ENOTEMPTY)]);
    CALL(0, [v removeItem:f named:name("nested") fromDirectory:folder replyHandler:ERROR_REPLY(0)]);
    FSItem *newFile = create(v, folder, "nested", FSItemTypeFile, 0);
    CHECK(attrs(v, newFile, 0).fileID != fileID);
    attrs(v, f, ESTALE);
    CALL(0, [v removeItem:newFile named:name("nested") fromDirectory:folder replyHandler:ERROR_REPLY(0)]);
    CALL(0, [v removeItem:folder named:name("moved") fromDirectory:root replyHandler:ERROR_REPLY(0)]);
    FSItem *persist = create(v, root, "persist", FSItemTypeFile, 0);
    CALL(0, [v openItem:persist withModes:FSVolumeOpenModesWrite replyHandler:ERROR_REPLY(0)]);
    put(v, persist, "kept", 4, 0, 0);
    __block BOOL unmounted = NO;
    [v unmountWithReplyHandler:^{ CHECK(!unmounted); unmounted = YES; }];
    CHECK(unmounted);
    CALL(0, [v deactivateWithOptions:0 replyHandler:ERROR_REPLY(0)]);
    put(v, persist, "x", 1, 0, EBUSY);
    CALL(0, [v closeItem:persist keepingModes:0 replyHandler:ERROR_REPLY(0)]);
    CHECK([v finish] == 0 && [v finish] == 0);
    CALL(ENXIO, [v synchronizeWithFlags:FSSyncFlagsWait replyHandler:ERROR_REPLY(ENXIO)]);
    stage("finished");
}

static void failure(OKDiskVolume *v, BOOL ambiguous)
{
    FSItem *root = activate(v);
    FSItem *f = lookup(v, root, ambiguous ? "disconnect" : "conflict", 0);
    CALL(0, [v openItem:f withModes:FSVolumeOpenModesWrite replyHandler:ERROR_REPLY(0)]);
    if (!ambiguous) stage("open"); // peer commits after this handle observed the old version
    int code = ambiguous ? EIO : ESTALE;
    put(v, f, "change", 6, 0, code);
    CALL(code, [v synchronizeWithFlags:FSSyncFlagsWait replyHandler:ERROR_REPLY(code)]);
    CALL(code, [v deactivateWithOptions:0 replyHandler:ERROR_REPLY(code)]);
    CHECK([v finish] == -code);
    CALL(code, [v closeItem:f keepingModes:0 replyHandler:ERROR_REPLY(code)]);
    if (ambiguous) {
        // No open handles remain: the volume barrier must still report uncertainty.
        CALL(EIO, [v synchronizeWithFlags:FSSyncFlagsWait replyHandler:ERROR_REPLY(EIO)]);
        CALL(EIO, [v deactivateWithOptions:0 replyHandler:ERROR_REPLY(EIO)]);
        CHECK([v finish] == -EIO);
    } else {
        CALL(0, [v synchronizeWithFlags:FSSyncFlagsWait replyHandler:ERROR_REPLY(0)]);
        CHECK([v finish] == 0);
    }
}

int main(int argc, char **argv)
{
    @autoreleasepool {
        CHECK(argc == 5);
        struct okdisk_fskit_record r = { .host = "127.0.0.1", .volume_name = "Callback test" };
        CHECK(strlcpy(r.port, argv[2], sizeof(r.port)) < sizeof(r.port));
        CHECK(strlcpy(r.directory_id, argv[3], sizeof(r.directory_id)) < sizeof(r.directory_id));
        CHECK(strlcpy(r.remote_root, argv[4], sizeof(r.remote_root)) < sizeof(r.remote_root));
        int rc;
        OKDiskVolume *v = [[OKDiskVolume alloc] initWithUUID:[NSUUID UUID] record:&r error:&rc];
        CHECK(v && rc == 0);
        if (!strcmp(argv[1], "exercise")) exercise(v);
        else if (!strcmp(argv[1], "conflict")) failure(v, NO);
        else if (!strcmp(argv[1], "ambiguous")) failure(v, YES);
        else abort();
    }
    return 0;
}
