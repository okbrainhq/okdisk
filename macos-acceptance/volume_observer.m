// Read-only Darwin observer. This tool cannot attach or eject any volume.
#import <Foundation/Foundation.h>
#include <stdio.h>
#include <string.h>
#include <sys/mount.h>

// Match the first-party controller's protected, browsable RW mount.
static int protected_rw(uint32_t flags) {
    const uint32_t required = MNT_NOSUID | MNT_NODEV | MNT_NOEXEC;
    return (flags & required) == required && !(flags & (MNT_RDONLY | MNT_DONTBROWSE));
}

static void row(const struct statfs *m) {
    // Use raw NUL-delimited fields; mount paths and sources may contain newlines.
    const char *values[] = {m->f_mntonname, m->f_mntfromname, m->f_fstypename};
    for (size_t j = 0; j < sizeof(values) / sizeof(*values); ++j)
        fwrite(values[j], 1, strlen(values[j]) + 1, stdout);
    printf("%u%c%d%c%d%c%d%c%d%c", m->f_owner, 0, !!(m->f_flags_ext & MNT_EXT_FSKIT), 0,
           protected_rw(m->f_flags), 0, m->f_fsid.val[0], 0, m->f_fsid.val[1], 0);
}

static int table(void) {
    struct statfs *mounts = NULL;
    int count = getmntinfo(&mounts, MNT_NOWAIT);
    if (count <= 0) {
        fprintf(stderr, "getmntinfo returned no volumes\n");
        return 1;
    }
    for (int i = 0; i < count; ++i) row(&mounts[i]);
    return fflush(stdout) != 0;
}

static int catalog(const char *point, const char *label) {
    NSString *path = @(point), *name = @(label);
    NSArray *keys = @[NSURLVolumeLocalizedNameKey, NSURLVolumeIsBrowsableKey, NSURLVolumeIsReadOnlyKey];
    NSArray<NSURL *> *volumes = [NSFileManager.defaultManager mountedVolumeURLsIncludingResourceValuesForKeys:nil
                                                                                           options:NSVolumeEnumerationSkipHiddenVolumes];
    for (NSURL *url in volumes) {
        if (![url.path isEqualToString:path]) continue;
        NSError *error = nil;
        NSDictionary *values = [url resourceValuesForKeys:keys error:&error];
        if ([values[NSURLVolumeIsBrowsableKey] isEqual:@YES] &&
            [values[NSURLVolumeIsReadOnlyKey] isEqual:@NO] &&
            [values[NSURLVolumeLocalizedNameKey] isEqualToString:name]) {
            puts("OS volume catalog: matching writable, browsable volume name (not a Finder visibility check)");
            return 0;
        }
        fprintf(stderr, "Mounted-volume metadata did not match: %s\n", (values ?: error).description.UTF8String);
        return 1;
    }
    fprintf(stderr, "Volume missing from the OS browsable-volume list\n");
    return 1;
}

int main(int argc, const char *argv[]) {
    @autoreleasepool {
        if (argc == 1) return table();
        if (argc == 3 && !strcmp(argv[1], "--fd")) {
            struct statfs fs;
            if (fstatfs(atoi(argv[2]), &fs) != 0) { perror("fstatfs"); return 1; }
            row(&fs);
            return fflush(stdout) != 0;
        }
        if (argc == 3) return catalog(argv[1], argv[2]);
        return 2;
    }
}
