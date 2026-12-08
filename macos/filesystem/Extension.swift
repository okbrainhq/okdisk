import FSKit

@main
struct OKDiskFilesystemExtension: UnaryFileSystemExtension {
    let fileSystem = OKDiskFileSystem()
}
