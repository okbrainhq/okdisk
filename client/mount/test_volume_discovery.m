// Scratch acceptance: use the OS mounted-volume list, not a folder lookup.
#import <Foundation/Foundation.h>
#include <stdio.h>
#include <sys/mount.h>

int main(int argc, const char *argv[]) {
    @autoreleasepool {
        if (argc != 3) return 2;
        NSString *path = @(argv[1]), *label = @(argv[2]);
        struct statfs fs;
        if (statfs(argv[1], &fs) || strcmp(fs.f_mntonname, argv[1]) || strcmp(fs.f_fstypename, "nfs") ||
            (fs.f_flags & (MNT_RDONLY | MNT_DONTBROWSE | MNT_AUTOMOUNTED))) {
            fprintf(stderr, "Expected a writable, browsable NFS filesystem\n");
            return 1;
        }
        NSArray *keys = @[NSURLVolumeURLKey, NSURLVolumeLocalizedNameKey, NSURLVolumeIsBrowsableKey];
        NSArray<NSURL *> *volumes = [NSFileManager.defaultManager mountedVolumeURLsIncludingResourceValuesForKeys:nil
                                                                                           options:NSVolumeEnumerationSkipHiddenVolumes];
        for (NSURL *url in volumes) {
            if (![url.path isEqualToString:path]) continue;
            NSError *error = nil;
            NSDictionary *values = [url resourceValuesForKeys:keys error:&error];
            NSURL *root = values[NSURLVolumeURLKey];
            if (![root.path isEqualToString:path] || ![values[NSURLVolumeIsBrowsableKey] boolValue] ||
                ![values[NSURLVolumeLocalizedNameKey] isEqualToString:label]) {
                fprintf(stderr, "Mounted-volume metadata did not match: %s\n", (values ?: error).description.UTF8String);
                return 1;
            }
            puts("PASS OS volume discovery: matches mount root, is browsable, and has the expected display name");
            return 0;
        }
        fprintf(stderr, "Volume missing from the OS browsable-volume list\n");
        return 1;
    }
}
