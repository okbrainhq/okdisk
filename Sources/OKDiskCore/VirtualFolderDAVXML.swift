import Foundation

// MARK: - T2.2/T2.4 DAV XML: namespace-aware parsing and response building
//
// All request XML is parsed with Foundation's XMLParser keyed by namespace URI (never hard-coded
// prefixes). All response XML is built by escaping text/attributes; property values are never
// interpolated unescaped.

/// A parsed XML element (namespace-aware, text collected from character data).
/// A reference type on purpose: the tree builder mutates elements through its stack, and the root
/// must observe those mutations.
final class DAVXMLElement {
    var name: String
    var namespace: String?
    var children: [DAVXMLElement] = []
    var text = ""

    init(name: String, namespace: String?) {
        self.name = name
        self.namespace = namespace
    }

    var isDAV: Bool { namespace == "DAV:" }

    func firstChild(_ name: String, in namespace: String? = "DAV:") -> DAVXMLElement? {
        children.first { $0.name == name && $0.namespace == namespace }
    }

    func children(_ name: String, in namespace: String? = "DAV:") -> [DAVXMLElement] {
        children.filter { $0.name == name && $0.namespace == namespace }
    }
}

/// Builds a namespace-aware XML tree from data. Throws on malformed XML.
func okdiskParseDAVXML(_ data: Data) throws -> DAVXMLElement {
    let parser = XMLParser(data: data)
    parser.shouldProcessNamespaces = true
    let builder = DAVXMLTreeBuilder()
    parser.delegate = builder
    guard parser.parse(), let root = builder.root else {
        throw VirtualFolderDAVXMLError.malformedXML
    }
    return root
}

enum VirtualFolderDAVXMLError: Error, Equatable {
    case malformedXML
    case unexpectedRoot
}

private final class DAVXMLTreeBuilder: NSObject, XMLParserDelegate {
    var root: DAVXMLElement?
    private var stack: [DAVXMLElement] = []

    func parser(_ parser: XMLParser, didStartElement elementName: String,
                namespaceURI: String?, qualifiedName qName: String?,
                attributes attributeDict: [String: String] = [:]) {
        let element = DAVXMLElement(name: elementName, namespace: namespaceURI)
        if let index = stack.indices.last {
            stack[index].children.append(element)
        } else {
            root = element
        }
        stack.append(element)
    }

    func parser(_ parser: XMLParser, foundCharacters string: String) {
        if let index = stack.indices.last {
            stack[index].text += string
        }
    }

    func parser(_ parser: XMLParser, didEndElement elementName: String,
                namespaceURI: String?, qualifiedName qName: String?) {
        if !stack.isEmpty { stack.removeLast() }
    }
}

// MARK: - XML escaping

func okdiskXMLEscapeText(_ s: String) -> String {
    var out = ""
    out.reserveCapacity(s.count)
    for scalar in s.unicodeScalars {
        switch scalar {
        case "&": out += "&amp;"
        case "<": out += "&lt;"
        case ">": out += "&gt;"
        default: out.unicodeScalars.append(scalar)
        }
    }
    return out
}

func okdiskXMLEscapeAttribute(_ s: String) -> String {
    var out = ""
    out.reserveCapacity(s.count)
    for scalar in s.unicodeScalars {
        switch scalar {
        case "&": out += "&amp;"
        case "<": out += "&lt;"
        case ">": out += "&gt;"
        case "\"": out += "&quot;"
        case "'": out += "&apos;"
        default: out.unicodeScalars.append(scalar)
        }
    }
    return out
}

// MARK: - PROPFIND body

/// What a PROPFIND body asked for (empty body = allprop).
enum VirtualFolderPropfindMode: Equatable {
    case allprop
    case propname
    case named([DAVPropertyName])
}

/// A property name as requested: DAV: namespace or an arbitrary namespace.
struct DAVPropertyName: Equatable, Hashable {
    var namespace: String
    var name: String

    static let dav = "DAV:"
}

func okdiskParsePropfindBody(_ data: Data) throws -> VirtualFolderPropfindMode {
    guard !data.isEmpty else { return .allprop }
    let root = try okdiskParseDAVXML(data)
    guard root.isDAV, root.name == "propfind" else { throw VirtualFolderDAVXMLError.unexpectedRoot }
    if let _ = root.firstChild("allprop") { return .allprop }
    if let _ = root.firstChild("propname") { return .propname }
    if let prop = root.firstChild("prop") {
        let names = prop.children.map { DAVPropertyName(namespace: $0.namespace ?? "", name: $0.name) }
        return .named(names)
    }
    return .allprop
}

// MARK: - PROPPATCH body

struct VirtualFolderPropertyChange: Equatable {
    var isSet: Bool
    var property: DAVPropertyName
    var value: String?
}

func okdiskParseProppatchBody(_ data: Data) throws -> [VirtualFolderPropertyChange] {
    let root = try okdiskParseDAVXML(data)
    guard root.isDAV, root.name == "propertyupdate" else { throw VirtualFolderDAVXMLError.unexpectedRoot }
    var changes: [VirtualFolderPropertyChange] = []
    for set in root.children("set") {
        if let prop = set.firstChild("prop") {
            for element in prop.children {
                changes.append(VirtualFolderPropertyChange(
                    isSet: true,
                    property: DAVPropertyName(namespace: element.namespace ?? "", name: element.name),
                    value: element.text.isEmpty ? nil : element.text
                ))
            }
        }
    }
    for remove in root.children("remove") {
        if let prop = remove.firstChild("prop") {
            for element in prop.children {
                changes.append(VirtualFolderPropertyChange(
                    isSet: false,
                    property: DAVPropertyName(namespace: element.namespace ?? "", name: element.name),
                    value: nil
                ))
            }
        }
    }
    return changes
}

// MARK: - LOCK body

struct VirtualFolderLockInfo: Equatable {
    var ownerXML: String?
    var shared: Bool
}

/// Parses an optional LOCK body. Empty body = defaults (exclusive, no owner).
func okdiskParseLockBody(_ data: Data) throws -> VirtualFolderLockInfo? {
    guard !data.isEmpty else { return nil }
    let root = try okdiskParseDAVXML(data)
    guard root.isDAV, root.name == "lockinfo" else { throw VirtualFolderDAVXMLError.unexpectedRoot }
    var shared = false
    if let scope = root.firstChild("lockscope") {
        if let _ = scope.firstChild("shared") { shared = true }
    }
    let ownerXML = root.firstChild("owner").map { okdiskSerializeElement($0) }
    return VirtualFolderLockInfo(ownerXML: ownerXML, shared: shared)
}

/// Re-serializes an element subtree (used to capture the raw `<D:owner>` XML).
func okdiskSerializeElement(_ element: DAVXMLElement) -> String {
    var s = "<"
    if let ns = element.namespace {
        switch ns {
        case "DAV:": s += "D:"
        default: s += "x:"
        }
    }
    s += element.name
    if let ns = element.namespace, ns != "DAV:" {
        s += " xmlns:x=\"\(okdiskXMLEscapeAttribute(ns))\""
    }
    s += ">"
    s += okdiskXMLEscapeText(element.text)
    for child in element.children {
        s += okdiskSerializeElement(child)
    }
    s += "</"
    if let ns = element.namespace {
        switch ns {
        case "DAV:": s += "D:"
        default: s += "x:"
        }
    }
    s += element.name
    s += ">"
    return s
}

// MARK: - Multistatus building

struct DAVPropfindProperty: Equatable {
    var namespace: String
    var name: String
    /// The pre-escaped element body (empty string = empty element). For propname mode the value is
    /// always empty.
    var valueXML: String
}

struct DAVPropfindPropstat: Equatable {
    var status: Int
    var properties: [DAVPropfindProperty]
}

struct DAVPropfindResponse: Equatable {
    var href: String
    var propstats: [DAVPropfindPropstat]
}

func okdiskBuildMultistatus(_ responses: [DAVPropfindResponse]) -> Data {
    var s = "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n"
    s += "<D:multistatus xmlns:D=\"DAV:\">"
    for response in responses {
        s += "<D:response><D:href>\(okdiskXMLEscapeText(response.href))</D:href>"
        for propstat in response.propstats {
            s += "<D:propstat><D:prop>"
            for property in propstat.properties {
                s += okdiskPropertyElement(property)
            }
            s += "</D:prop><D:status>HTTP/1.1 \(propstat.status) \(okdiskStatusReason(propstat.status))</D:status></D:propstat>"
        }
        s += "</D:response>"
    }
    s += "</D:multistatus>"
    return Data(s.utf8)
}

func okdiskPropertyElement(_ property: DAVPropfindProperty) -> String {
    let prefix: String
    var xmlns = ""
    switch property.namespace {
    case "DAV:":
        prefix = "D:"
    case "":
        prefix = ""
    default:
        prefix = "x:"
        xmlns = " xmlns:x=\"\(okdiskXMLEscapeAttribute(property.namespace))\""
    }
    return "<\(prefix)\(property.name)\(xmlns)>\(property.valueXML)</\(prefix)\(property.name)>"
}

func okdiskBuildDAVErrorXML(_ errorName: String) -> Data {
    let s = "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<D:error xmlns:D=\"DAV:\"><D:\(errorName)/></D:error>"
    return Data(s.utf8)
}

// MARK: - supportedlock / lockdiscovery

func okdiskSupportedLockXML() -> String {
    "<D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>"
}

/// Builds `<D:lockdiscovery>` content for the given live leases on `href`.
func okdiskLockDiscoveryXML(leases: [VirtualLockLease], href: String) -> String {
    var s = ""
    for lease in leases {
        let remaining = max(1, Int(okdiskParseUTC(lease.expiresAtUTC)?.timeIntervalSinceNow.rounded(.up) ?? 3600))
        let depth = lease.depth == .infinity ? "infinity" : "0"
        let owner: String
        if let ownerXML = lease.ownerXML, !ownerXML.isEmpty {
            owner = okdiskXMLEscapeText(ownerXML)
        } else {
            owner = ""
        }
        s += "<D:activelock>"
        s += "<D:locktype><D:write/></D:locktype>"
        s += "<D:lockscope><D:exclusive/></D:lockscope>"
        s += "<D:depth>\(depth)</D:depth>"
        s += "<D:owner>\(owner)</D:owner>"
        s += "<D:timeout>Second-\(remaining)</D:timeout>"
        s += "<D:locktoken><D:href>\(okdiskXMLEscapeText(lease.token))</D:href></D:locktoken>"
        s += "<D:lockroot><D:href>\(okdiskXMLEscapeText(href))</D:href></D:lockroot>"
        s += "</D:activelock>"
    }
    return s
}

// MARK: - DAV href encoding

/// Percent-encodes one path segment: every byte outside the RFC 3986 unreserved set is escaped.
func okdiskDAVEncodeSegment(_ segment: String) -> String {
    var out = ""
    for byte in segment.utf8 {
        switch byte {
        case 0x41...0x5A, 0x61...0x7A, 0x30...0x39, 0x2D, 0x2E, 0x5F, 0x7E:
            out.append(Character(UnicodeScalar(byte)))
        default:
            out += String(format: "%%%02X", byte)
        }
    }
    return out
}

/// Builds the response href for a relative path. Collection hrefs always end with `/`.
func okdiskDAVHref(capability: String, relativePath: String, isCollection: Bool) -> String {
    var s = "/dav/v1/\(capability)"
    if !relativePath.isEmpty {
        for component in relativePath.split(separator: "/") {
            s += "/" + okdiskDAVEncodeSegment(String(component))
        }
    }
    if isCollection { s += "/" }
    return s
}
