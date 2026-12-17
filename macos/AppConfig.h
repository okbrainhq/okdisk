#import <Foundation/Foundation.h>

typedef NS_ENUM(NSInteger, ODBackend) {
    ODBackendGo = 0,
    ODBackendC = 1,
};

typedef NS_OPTIONS(NSUInteger, ODBackendMask) {
    ODBackendMaskNone = 0,
    ODBackendMaskGo = 1u << 0,
    ODBackendMaskC = 1u << 1,
};

NSString *ODBackendIdentifier(ODBackend backend);
NSString *ODBackendShortName(ODBackend backend);
NSString *ODBackendMenuTitle(ODBackend backend);
BOOL ODBackendFromIdentifier(NSString *identifier, ODBackend *outBackend);

BOOL ODLoadPersistedBackend(NSURL *root, ODBackend *outBackend, BOOL *outFound, NSString **error);
BOOL ODCheckBackendPersistenceWritable(NSURL *root, NSString **error);
BOOL ODSavePersistedBackend(NSURL *root, ODBackend backend, NSString **error);

@interface ODConfig : NSObject
@property(nonatomic, readonly) uint16_t port;
@property(nonatomic, readonly) NSURL *root;
@property(nonatomic, readonly) NSArray<NSString *> *command;
@property(nonatomic, readonly) ODBackendMask availableBackends;
@property(nonatomic, readonly) ODBackend defaultBackend;
- (BOOL)supportsBackend:(ODBackend)backend;
- (NSArray<NSString *> *)commandForBackend:(ODBackend)backend;
@end

// Arguments exclude argv[0]. Dependencies are resolved from the supplied app bundle.
typedef ODConfig *(*ODConfigFactory)(NSBundle *, NSArray<NSString *> *, NSString **);
ODConfig *ODServerConfig(NSBundle *bundle, NSArray<NSString *> *arguments, NSString **error);
