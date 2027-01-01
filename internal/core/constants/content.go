package constants

const (
	DefaultContentTypeJSON = ContentTypeJSON

	// Standard Content Types
	ContentTypeJSON           = "application/json"
	ContentTypeText           = "text/plain"
	ContentTypePrometheus     = "text/plain; version=0.0.4; charset=utf-8"
	ContentTypeHTML           = "text/html"
	ContentTypeXML            = "application/xml"
	ContentTypeJavaScript     = "application/javascript"
	ContentTypeCSS            = "text/css"
	ContentTypeFormURLEncoded = "application/x-www-form-urlencoded"

	// Streaming Content Types
	ContentTypeEventStream = "text/event-stream"
	ContentTypeNDJSON      = "application/x-ndjson"
	ContentTypeStreamJSON  = "application/stream+json"
	ContentTypeJSONSeq     = "application/json-seq"
	ContentTypeTextUTF8    = "text/plain; charset=utf-8"

	// Binary/Document Content Types
	ContentTypePDF            = "application/pdf"
	ContentTypeZIP            = "application/zip"
	ContentTypeGZIP           = "application/gzip"
	ContentTypeTAR            = "application/x-tar"
	ContentTypeRAR            = "application/x-rar"
	ContentType7Z             = "application/x-7z-compressed"
	ContentTypeOctetStream    = "application/octet-stream"
	ContentTypeExcel          = "application/vnd.ms-excel"
	ContentTypeWordDOCX       = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	ContentTypeOfficeDocument = "application/vnd.openxmlformats-officedocument"
	ContentTypeWordDOC        = "application/msword"
	ContentTypePowerPoint     = "application/vnd.ms-powerpoint"

	// Image Content Types
	ContentTypeImagePNG  = "image/png"
	ContentTypeImageJPEG = "image/jpeg"
	ContentTypeImageWebP = "image/webp"
	ContentTypeImageSVG  = "image/svg+xml"

	// Video Content Types
	ContentTypeVideoMP4  = "video/mp4"
	ContentTypeVideoWebM = "video/webm"

	// Media Type Prefixes
	ContentTypePrefixImage = "image/"
	ContentTypePrefixVideo = "video/"
	ContentTypePrefixAudio = "audio/"
	ContentTypePrefixFont  = "font/"
	ContentTypePrefixModel = "model/"

	// Combined Accept Headers
	AcceptJSONTextAny = "application/json, text/plain, */*"

	// Standard HTTP Headers
	HeaderContentType       = "Content-Type"
	HeaderContentEncoding   = "Content-Encoding"
	HeaderAccept            = "Accept"
	HeaderAuthorization     = "Authorization"
	HeaderUserAgent         = "User-Agent"
	HeaderCacheControl      = "Cache-Control"
	HeaderCookie            = "Cookie"
	HeaderVia               = "Via"
	HeaderAcceptEncoding    = "Accept-Encoding"
	HeaderConnection        = "Connection"
	HeaderKeepAlive         = "Keep-Alive"
	HeaderProxyAuthenticate = "Proxy-Authenticate"
	HeaderTE                = "TE"
	HeaderTrailer           = "Trailer"
	HeaderTransferEncoding  = "Transfer-Encoding"
	HeaderUpgrade           = "Upgrade"

	// Proxy/Forwarding Headers
	HeaderXForwardedFor   = "X-Forwarded-For"
	HeaderXForwardedProto = "X-Forwarded-Proto"
	HeaderXForwardedHost  = "X-Forwarded-Host"
	HeaderXRealIP         = "X-Real-IP"
	HeaderXProxiedBy      = "X-Proxied-By"

	// Rate Limiting Headers
	HeaderXRateLimitLimit     = "X-RateLimit-Limit"
	HeaderXRateLimitRemaining = "X-RateLimit-Remaining"
	HeaderXRateLimitReset     = "X-RateLimit-Reset"
	HeaderRetryAfter          = "Retry-After"

	// Custom/API Headers
	HeaderXRequestID         = "X-Request-ID"
	HeaderXModel             = "X-Model"
	HeaderXAPIKey            = "X-Api-Key"    //nolint:gosec // We're just using the header name, not a credential
	HeaderXAuthToken         = "X-Auth-Token" //nolint:gosec // We're just using the header name, not a credential
	HeaderXServedBy          = "X-Served-By"
	HeaderProxyAuthorization = "Proxy-Authorization"

	// Cloudflare Headers
	HeaderCFConnectingIP = "CF-Connecting-IP"

	// Profile Detection Headers
	HeaderXProfileOllamaVersion = "X-Ollama-Version"

	// Olla-Specific Headers
	HeaderXOllaRequestID       = "X-Olla-Request-ID"
	HeaderXOllaEndpoint        = "X-Olla-Endpoint"
	HeaderXOllaBackendType     = "X-Olla-Backend-Type"
	HeaderXOllaModel           = "X-Olla-Model"
	HeaderXOllaResponseTime    = "X-Olla-Response-Time"
	HeaderXOllaRoutingStrategy = "X-Olla-Routing-Strategy"
	HeaderXOllaRoutingDecision = "X-Olla-Routing-Decision"
	HeaderXOllaRoutingReason   = "X-Olla-Routing-Reason"
	HeaderXOllaMode            = "X-Olla-Mode"
	HeaderXOllaPartial         = "X-Olla-Partial" // merged /api/ps answer is missing endpoints
	HeaderXOllaRank            = "X-Olla-Rank"    // rank the request was routed by, only with rank routing on

	// HeaderXOllaQueueTime is how long the request waited for a free place, only if it did.
	HeaderXOllaQueueTime = "X-Olla-Queue-Time"

	// Quality floor headers
	// HeaderXSaguaroClient names the client to a Saguaro, for display only.
	HeaderXSaguaroClient   = "X-Saguaro-Client"
	HeaderXSaguaroChatTag  = "X-Saguaro-Chat-Tag"
	HeaderXSaguaroRank     = "X-Saguaro-Rank"
	HeaderXSaguaroPriority = "X-Saguaro-Priority"
	// HeaderXSaguaroRequestID names one attempt, so that it can be found in GET /requests.
	HeaderXSaguaroRequestID = "X-Saguaro-Request-Id"
	HeaderXPriorityRank     = "X-Priority-Rank"
	HeaderXOllaTask         = "X-Olla-Task"        // to a peer: the task that the request was for
	HeaderXOllaMinQuality   = "X-Olla-Min-Quality" // request: lowest acceptable quality tier
	// HeaderXOllaPeerWait asks a peer to let the request wait for a place there. Only Olla
	// itself sets it, and only for a peer.
	HeaderXOllaPeerWait = "X-Olla-Peer-Wait"

	// HeaderXOllaMinContext tells a peer how long requests for the task may be, in tokens. Only
	// Olla itself sets it, and only for a peer.
	HeaderXOllaMinContext = "X-Olla-Min-Context"

	// HeaderXOllaHost names the hosts that a request from another Olla is for, one or a list.
	// It is only taken from a client with show_hosts, and never passed on.
	HeaderXOllaHost = "X-Olla-Host"

	// UnservedNoHost is the HeaderXOllaUnserved of a request that names no host that the
	// client may use.
	UnservedNoHost = "no-host"

	// UnservedWaiting is the HeaderXOllaUnserved of a request that waited as long as it was
	// asked to, and has its turn again when it is sent once more. Any other value is a plain
	// refusal.
	UnservedWaiting = "waiting"

	// HeaderXOllaUnserved tells a calling Olla that no host was given the request, so it is
	// safe to send elsewhere.
	HeaderXOllaUnserved = "X-Olla-Unserved"

	// HeaderXOllaViewerKey is how a reverse proxy vouches for a dashboard visitor. A header
	// of its own, so that the key cannot pass for a client's, nor a visitor's key for it.
	HeaderXOllaViewerKey = "X-Olla-Viewer-Key"

	HeaderXOllaDegraded = "X-Olla-Degraded" // response: "min=<tier> got=<tier>" when it was not met

	// Sticky session headers
	HeaderXOllaSessionID       = "X-Olla-Session-ID"        // client-supplied or echoed session identifier
	HeaderXOllaStickySession   = "X-Olla-Sticky-Session"    // hit | miss | repin | disabled
	HeaderXOllaStickyKeySource = "X-Olla-Sticky-Key-Source" // session_header | prefix_hash | auth_header | ip | none
)
