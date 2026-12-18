#import "AppConfigInternal.h"

NSURL *ODHelpersURL(NSBundle *bundle) {
    return [[bundle.bundleURL URLByAppendingPathComponent:@"Contents" isDirectory:YES]
        URLByAppendingPathComponent:@"Helpers" isDirectory:YES];
}

@implementation ODConfig
+ (instancetype)parseArguments:(NSArray<NSString *> *)argv defaultPort:(uint16_t)port
               applicationName:(NSString *)name python:(NSString * __strong *)python error:(NSString **)error {
    ODConfig *c = [[self alloc] init];
    c->_port = port;
    for (NSUInteger i = 0; i < argv.count; i++) {
        NSString *flag = argv[i];
        if ([flag hasPrefix:@"-psn_"]) continue;  // older Launch Services process serial number
        NSString *value = i + 1 < argv.count ? argv[++i] : @"";
        if ([flag isEqualToString:@"--port"]) {
            int port = 0;
            NSScanner *scanner = [NSScanner scannerWithString:value];
            scanner.charactersToBeSkipped = nil;
            if ([scanner scanInt:&port] && scanner.isAtEnd && port >= 1 && port <= 65535) { c->_port = port; continue; }
        } else if ([flag isEqualToString:@"--state-root"] && [value hasPrefix:@"/"] && value.length > 1) {
            c->_root = [NSURL fileURLWithPath:value.stringByStandardizingPath isDirectory:YES];
            continue;
        } else if (python && [flag isEqualToString:@"--python"] && [value hasPrefix:@"/"]) {
            *python = value;
            continue;
        }
        *error = [NSString stringWithFormat:@"Invalid launch argument: %@", flag];
        return nil;
    }
    if (!c->_root) {
        NSURL *support = [NSFileManager.defaultManager URLsForDirectory:NSApplicationSupportDirectory inDomains:NSUserDomainMask].firstObject;
        if (!support) { *error = @"Cannot find Application Support"; return nil; }
        c->_root = [support URLByAppendingPathComponent:name isDirectory:YES];
    }
    return c;
}
@end
