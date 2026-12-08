#import <Foundation/Foundation.h>
#import <FSKit/FSClient.h>
#import <Security/Security.h>
#import "filesystem.h"

static NSDictionary *attributes(NSBundle *extension) {
    id value = [extension objectForInfoDictionaryKey:@"EXAppExtensionAttributes"];
    return [value isKindOfClass:NSDictionary.class] ? value : nil;
}

static NSString *shortName(NSBundle *extension) {
    id value = attributes(extension)[@"FSShortName"];
    return [value isKindOfClass:NSString.class] ? value : nil;
}

static NSDictionary *signing(NSURL *url) {
    SecStaticCodeRef code = NULL;
    CFDictionaryRef info = NULL;
    if (SecStaticCodeCreateWithPath((__bridge CFURLRef)url, kSecCSDefaultFlags, &code) != errSecSuccess) return nil;
    if (SecStaticCodeCheckValidity(code, kSecCSStrictValidate, NULL) == errSecSuccess)
        (void)SecCodeCopySigningInformation(code, kSecCSSigningInformation, &info);
    CFRelease(code);
    return CFBridgingRelease(info);
}

const char *filesystem_preflight(const char *client, char type[MFSTYPENAMELEN]) {
    @autoreleasepool {
        *type = 0;
        if (@available(macOS 26.0, *)) {
            NSString *path = [[NSFileManager defaultManager] stringWithFileSystemRepresentation:client length:strlen(client)];
            NSURL *url = [NSURL fileURLWithPath:path];
            NSURL *dir = url.URLByDeletingLastPathComponent;
            if (![dir.lastPathComponent isEqualToString:@"Helpers"] ||
                ![dir.URLByDeletingLastPathComponent.lastPathComponent isEqualToString:@"Contents"])
                return "Native mounts require the packaged OKDisk Client app with its embedded FSKit extension.";
            NSBundle *app = [NSBundle bundleWithURL:dir.URLByDeletingLastPathComponent.URLByDeletingLastPathComponent];
            NSURL *pluginsURL = app.builtInPlugInsURL;
            if (!pluginsURL) return "Native mounts require the packaged OKDisk Client app with its embedded FSKit extension.";
            NSArray<NSURL *> *plugins = [NSFileManager.defaultManager contentsOfDirectoryAtURL:pluginsURL
                         includingPropertiesForKeys:nil options:NSDirectoryEnumerationSkipsHiddenFiles error:nil];
            NSBundle *extension = nil;
            for (NSURL *item in plugins) {
                if (![item.pathExtension isEqualToString:@"appex"]) continue;
                NSBundle *candidate = [NSBundle bundleWithURL:item];
                if (![attributes(candidate)[@"EXExtensionPointIdentifier"] isEqualToString:@"com.apple.fskit.fsmodule"]) continue;
                if (extension) return "Client contains more than one FSKit module; rebuild the OKDisk Client.";
                extension = candidate;
            }
            if (!extension) return "OKDisk Client is missing its embedded FSKit extension; rebuild or reinstall the Client.";
            NSString *minimum = [extension objectForInfoDictionaryKey:@"LSMinimumSystemVersion"];
            NSOperatingSystemVersion actual = NSProcessInfo.processInfo.operatingSystemVersion;
            NSString *current = [NSString stringWithFormat:@"%ld.%ld.%ld", (long)actual.majorVersion, (long)actual.minorVersion, (long)actual.patchVersion];
            if ([minimum isKindOfClass:NSString.class] && [current compare:minimum options:NSNumericSearch] == NSOrderedAscending)
                return "This OKDisk filesystem build requires a newer macOS version. Browser access still works.";
            NSString *name = shortName(extension);
            NSCharacterSet *allowed = [NSCharacterSet characterSetWithCharactersInString:@"abcdefghijklmnopqrstuvwxyz0123456789_"];
            if (!name.length || name.length >= MFSTYPENAMELEN ||
                [name rangeOfCharacterFromSet:allowed.invertedSet].location != NSNotFound ||
                !app.bundleIdentifier || ![extension.bundleIdentifier hasPrefix:[app.bundleIdentifier stringByAppendingString:@"."]] ||
                ![attributes(extension)[@"FSSupportsPathURLs"] isEqual:@YES] ||
                ![attributes(extension)[@"FSRequiresSecurityScopedPathURLResources"] isEqual:@YES] ||
                [attributes(extension)[@"FSSupportsBlockResources"] boolValue])
                return "Embedded OKDisk filesystem metadata is incompatible with this Client.";
            NSDictionary *extensionSig = signing(extension.bundleURL), *appSig = signing(app.bundleURL);
            if (!extensionSig || !appSig) return "OKDisk Client or its embedded filesystem extension is unsigned or its signature is invalid.";
            NSString *team = extensionSig[(__bridge NSString *)kSecCodeInfoTeamIdentifier];
            if (!team && [[app objectForInfoDictionaryKey:@"OKDiskSigningMode"] isEqualToString:@"adhoc"])
                return "This ad hoc development build cannot mount. Rebuild with a paid-team FSKit provisioning profile and local signing identity.";
            if ([[extension objectForInfoDictionaryKey:@"OKDiskFSKitPrototype"] isEqual:@YES])
                return "This extension is a read-only prototype and does not support OKDisk native read/write mounts.";
            NSString *appTeam = appSig[(__bridge NSString *)kSecCodeInfoTeamIdentifier];
            NSDictionary *entitlements = extensionSig[(__bridge NSString *)kSecCodeInfoEntitlementsDict];
            if (!team.length || ![appTeam isEqualToString:team] ||
                ![entitlements[@"com.apple.developer.fskit.fsmodule"] isEqual:@YES] ||
                ![NSFileManager.defaultManager isReadableFileAtPath:[extension.bundlePath stringByAppendingPathComponent:@"Contents/embedded.provisionprofile"]])
                return "OKDisk filesystem is not signed and provisioned for FSKit by the same team as the Client.";

            dispatch_semaphore_t complete = dispatch_semaphore_create(0);
            __block NSArray<FSModuleIdentity *> *installed;
            [FSClient.sharedInstance fetchInstalledExtensionsWithCompletionHandler:^(NSArray<FSModuleIdentity *> *modules, NSError *error) {
                if (!error) installed = modules;
                dispatch_semaphore_signal(complete);
            }];
            if (dispatch_semaphore_wait(complete, dispatch_time(DISPATCH_TIME_NOW, 2 * NSEC_PER_SEC)) || !installed)
                return "Could not query macOS for enabled filesystem extensions. No native mount was attempted.";
            NSURL *expected = extension.bundleURL.URLByResolvingSymlinksInPath;
            bool registered = false, enabled = false;
            for (FSModuleIdentity *module in installed) {
                if ([module.bundleIdentifier isEqualToString:extension.bundleIdentifier] &&
                    [module.url.URLByResolvingSymlinksInPath.path isEqualToString:expected.path]) {
                    registered = true;
                    enabled |= module.isEnabled;
                } else if (module.isEnabled && ([module.bundleIdentifier isEqualToString:extension.bundleIdentifier] ||
                           [shortName([NSBundle bundleWithURL:module.url]) isEqualToString:name])) {
                    return "An enabled copy or another filesystem conflicts with this OKDisk extension. Check File System Extensions.";
                }
            }
            if (!registered) return "macOS has not registered this copy of the OKDisk filesystem. Open this Client app and check File System Extensions.";
            if (!enabled) return "OKDisk filesystem is not enabled. Enable this copy in System Settings > General > Login Items & Extensions > File System Extensions.";
            strlcpy(type, name.UTF8String, MFSTYPENAMELEN);
            return NULL;
        }
        return "Native OKDisk volumes require macOS 26 or later. Browser access still works.";
    }
}

bool filesystem_source_equals(const char *source, const char *resource) {
    if (!strcmp(source, resource)) return true;
    @autoreleasepool {
        if (strncmp(source, "file:///", 8)) return false;
        NSString *text = [NSString stringWithUTF8String:source];
        if (!text) return false;
        NSURLComponents *url = [NSURLComponents componentsWithString:text];
        if (!url || url.host.length || url.user || url.password || url.port || url.query || url.fragment) return false;
        NSString *path = url.path;
        if (!path) return false;
        if ([path hasSuffix:@"/"]) path = [path substringToIndex:path.length - 1];
        const char *local = path.fileSystemRepresentation;
        return local && !strcmp(local, resource);
    }
}
