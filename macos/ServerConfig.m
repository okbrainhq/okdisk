#import "AppConfigInternal.h"

ODConfig *ODServerConfig(NSBundle *bundle, NSArray<NSString *> *arguments, NSString **error) {
    NSString *python = @"/usr/bin/python3";
    ODConfig *config = [ODConfig parseArguments:arguments defaultPort:8770 applicationName:@"OKDisk Server"
                                        python:&python error:error];
    if (!config) return nil;
    NSURL *helpers = ODHelpersURL(bundle);
    NSString *port = [@(config.port) stringValue];
    NSString *state = [config.root URLByAppendingPathComponent:@"state" isDirectory:YES].path;
    NSFileManager *fm = NSFileManager.defaultManager;
    NSString *daemon = [bundle.resourceURL URLByAppendingPathComponent:@"service/okdiskd.py"].path;
    NSString *cli = [helpers URLByAppendingPathComponent:@"okdiskctl"].path;
    if (![fm isExecutableFileAtPath:python]) { *error = @"Python 3 not found; install Command Line Tools or pass --python"; return nil; }
    if (![fm isReadableFileAtPath:daemon] || ![fm isExecutableFileAtPath:cli]) {
        *error = @"Incomplete Server bundle (okdiskd or okdiskctl missing)"; return nil;
    }
    config.command = @[python, @"-I", @"-B", @"-u", daemon, @"--cli", cli, @"--state", state,
                    @"--service-dir", [config.root URLByAppendingPathComponent:@"service" isDirectory:YES].path,
                    @"--admin-port", port];
    return config;
}
