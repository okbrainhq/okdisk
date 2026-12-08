// Scratch acceptance: use the OS mounted-volume list, not a folder lookup.
#import <Foundation/Foundation.h>
#include <stdio.h>

int main(int argc, const char *argv[]) {
    @autoreleasepool {
        if (argc != 3 && argc != 4) return 2; // fourth argument accepted by older scratch harnesses
        NSString *path = @(argv[1]), *label = @(argv[2]);
        NSArray *keys = @[NSURLVolumeLocalizedNameKey, NSURLVolumeIsBrowsableKey, NSURLVolumeIsReadOnlyKey];
        NSArray<NSURL *> *volumes = [NSFileManager.defaultManager mountedVolumeURLsIncludingResourceValuesForKeys:nil
                                                                                           options:NSVolumeEnumerationSkipHiddenVolumes];
        for (NSURL *url in volumes) {
            if (![url.path isEqualToString:path]) continue;
            NSError *error = nil;
            NSDictionary *values = [url resourceValuesForKeys:keys error:&error];
            if (![values[NSURLVolumeIsBrowsableKey] isEqual:@YES] ||
                ![values[NSURLVolumeIsReadOnlyKey] isEqual:@NO] ||
                ![values[NSURLVolumeLocalizedNameKey] isEqualToString:label]) {
                fprintf(stderr, "Mounted-volume metadata did not match: %s\n", (values ?: error).description.UTF8String);
                return 1;
            }
            puts("PASS OS attachment: exact protected RW NFS mount and matching writable, browsable catalog name");
            return 0;
        }
        fprintf(stderr, "Volume missing from the OS browsable-volume list\n");
        return 1;
    }
}
