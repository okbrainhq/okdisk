// Run the embedded UI in an ephemeral WebKit browser, without Safari or its profile.
#import <AppKit/AppKit.h>
#import <WebKit/WebKit.h>

static id waitFor(WKWebView *web, NSString *script) {
    NSTimeInterval deadline = NSProcessInfo.processInfo.systemUptime + 8;
    while (NSProcessInfo.processInfo.systemUptime < deadline) {
        __block BOOL done = NO;
        __block id result = nil;
        [web evaluateJavaScript:script completionHandler:^(id value, NSError *error) {
            if (!error) result = value;
            done = YES;
        }];
        do {
            [NSRunLoop.currentRunLoop runUntilDate:[NSDate dateWithTimeIntervalSinceNow:0.03]];
        } while (!done && NSProcessInfo.processInfo.systemUptime < deadline);
        if ([result isKindOfClass:NSString.class] && [result length]) return result;
    }
    fprintf(stderr, "Timed out waiting for: %s\n", script.UTF8String);
    return nil;
}

int main(int argc, const char **argv) {
    if (argc != 4) return 2;  // UI URL, upstream host, upstream port
    @autoreleasepool {
        [NSApplication sharedApplication];
        WKWebViewConfiguration *config = [WKWebViewConfiguration new];
        config.websiteDataStore = WKWebsiteDataStore.nonPersistentDataStore;
        WKWebView *web = [[WKWebView alloc] initWithFrame:NSMakeRect(0, 0, 800, 600) configuration:config];
        [web loadRequest:[NSURLRequest requestWithURL:[NSURL URLWithString:@(argv[1])]]];
        if (!waitFor(web, @"document.querySelector('#endpoint')?.textContent.startsWith('Remote') ? 'ready' : ''")) return 1;
        NSString *submit = [NSString stringWithFormat:
            @"document.querySelector('[data-tab=settings]').click();"
             "document.querySelector('#host').value='%s'; document.querySelector('#port').value='%s';"
             "document.querySelector('#save-config button').click();", argv[2], argv[3]];
        [web evaluateJavaScript:submit completionHandler:nil];
        NSString *status = waitFor(web, @"document.querySelector('#config-status')?.textContent");
        if (!status) return 1;
        puts(status.UTF8String);
        if (![status hasPrefix:@"Saved."]) return 1;
        NSString *share = waitFor(web, @"document.querySelector('#file-entries table') && document.querySelector('#file-dir option:checked')?.textContent");
        if (!share) return 1;
        puts(share.UTF8String);
        return 0;
    }
}
