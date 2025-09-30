// main.go
package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"log" // Added for logging
	"net"
	"net/http"
	"strings"
	"sync" // Added to manage goroutines
	"time"
)

var httpClient = &http.Client{
	Timeout: 60 * time.Second,
}

const AMPLITUDE_API_URL = "https://api2.amplitude.com"

// getRealClientIP detects the real client IP from various sources
func getRealClientIP(r *http.Request) string {
	// Priority order for detecting real client IP:
	// 1. X-Forwarded-For (first IP if multiple)
	// 2. X-Real-IP
	// 3. RemoteAddr

	// Check X-Forwarded-For header first
	xForwardedFor := r.Header.Get("X-Forwarded-For")
	if xForwardedFor != "" {
		ips := strings.Split(xForwardedFor, ",")
		if len(ips) > 0 {
			clientIP := strings.TrimSpace(ips[0])
			if net.ParseIP(clientIP) != nil {
				return clientIP
			}
		}
	}

	// Check X-Real-IP header
	xRealIP := r.Header.Get("X-Real-IP")
	if xRealIP != "" {
		clientIP := strings.TrimSpace(xRealIP)
		if net.ParseIP(clientIP) != nil {
			return clientIP
		}
	}

	// Fallback to RemoteAddr
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// If SplitHostPort fails, try the whole RemoteAddr
		if net.ParseIP(r.RemoteAddr) != nil {
			return r.RemoteAddr
		}
		return ""
	}

	if net.ParseIP(ip) != nil {
		return ip
	}

	return ""
}

// extractClientIP extracts the first IP address from X-Forwarded-For header
func extractClientIP(r *http.Request) string {
	return getRealClientIP(r)
}

// addClientIPToPayload adds the client IP to the JSON payload
func addClientIPToPayload(bodyBytes []byte, clientIP string) ([]byte, error) {
	var payload map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		return nil, err
	}

	// Add the client IP to the payload
	payload["ip"] = clientIP

	// Marshal back to JSON
	return json.Marshal(payload)
}

func AmpProxy(w http.ResponseWriter, r *http.Request) {
	// 1. Create a WaitGroup to manage our goroutine.
	var wg sync.WaitGroup

	// Start a non-blocking background task.
	wg.Add(1) // 2. Tell the WaitGroup we are starting one goroutine.
	go func(method, path string) {
		defer wg.Done() // 3. Tell the WaitGroup when this goroutine is finished.
		// This is where you would do background work, like logging to another service.
		log.Printf("Request proxied: %s %s", method, path)
	}(r.Method, r.URL.Path)

	// --- The proxy logic remains the same ---
	forwardPath := r.URL.RequestURI()
	forwardPath = strings.TrimPrefix(forwardPath, "/amplitude")
	targetURL := fmt.Sprintf("%s%s", AMPLITUDE_API_URL, forwardPath)

	// Handle JSON request body
	var requestBody io.Reader = r.Body
	if r.Header.Get("Content-Type") == "application/json" && r.Body != nil {
		// Read the request body
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, fmt.Sprintf("Error reading request body: %v", err), http.StatusBadRequest)
			return
		}
		r.Body.Close()

		// Validate JSON if it's not empty
		if len(bodyBytes) > 0 {
			var jsonData interface{}
			if err := json.Unmarshal(bodyBytes, &jsonData); err != nil {
				http.Error(w, fmt.Sprintf("Invalid JSON in request body: %v", err), http.StatusBadRequest)
				return
			}

			// Extract client IP from X-Forwarded-For header
			clientIP := extractClientIP(r)
			if clientIP != "" {
				// Modify JSON to include the client IP
				modifiedBodyBytes, err := addClientIPToPayload(bodyBytes, clientIP)
				if err != nil {
					log.Printf("Error adding client IP to payload: %v", err)
					// Continue with original payload if modification fails
				} else {
					bodyBytes = modifiedBodyBytes
				}
			}
		}

		// Create a new reader from the validated JSON
		requestBody = strings.NewReader(string(bodyBytes))
	}

	proxyReq, err := http.NewRequest(r.Method, targetURL, requestBody)
	if err != nil {
		http.Error(w, fmt.Sprintf("Error creating request: %v", err), http.StatusInternalServerError)
		return
	}

	// Get real client IP for X-Forwarded-For transformation
	realClientIP := getRealClientIP(r)

	for key, values := range r.Header {
		lowerKey := strings.ToLower(key)
		if lowerKey == "host" || strings.HasPrefix(lowerKey, "x-forwarded-") || strings.HasPrefix(lowerKey, "x-cloud-") {
			continue
		}
		for _, value := range values {
			proxyReq.Header.Add(key, value)
		}
	}

	// Transform X-Forwarded-For header to always contain real client IP
	if realClientIP != "" {
		proxyReq.Header.Set("X-Forwarded-For", realClientIP)
		log.Printf("Transformed X-Forwarded-For header to: %s", realClientIP)
	}

	resp, err := httpClient.Do(proxyReq)
	if err != nil {
		http.Error(w, fmt.Sprintf("Error sending proxy request: %v", err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	excludedHeaders := map[string]bool{
		"connection":          true,
		"keep-alive":          true,
		"proxy-authenticate":  true,
		"proxy-authorization": true,
		"te":                  true,
		"trailers":            true,
		"transfer-encoding":   true,
		"upgrade":             true,
	}

	for key, values := range resp.Header {
		if !excludedHeaders[strings.ToLower(key)] {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
	}

	// Add X-Forwarded-For header to response if client IP was extracted
	clientIP := extractClientIP(r)
	if clientIP != "" {
		w.Header().Set("X-Forwarded-For", clientIP)
	}

	// Ensure proper Content-Type for JSON responses
	if resp.Header.Get("Content-Type") == "application/json" {
		w.Header().Set("Content-Type", "application/json")
	}

	// The response is sent back to the client here.
	w.WriteHeader(resp.StatusCode)

	// Handle JSON response body
	if resp.Header.Get("Content-Type") == "application/json" {
		// Read the response body
		bodyBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			// If we can't read the response, send a JSON error
			errorResponse := map[string]string{
				"error": "Failed to read response body",
			}
			jsonError, _ := json.Marshal(errorResponse)
			w.Header().Set("Content-Type", "application/json")
			w.Write(jsonError)
			return
		}

		// Validate JSON response
		var jsonData interface{}
		if err := json.Unmarshal(bodyBytes, &jsonData); err != nil {
			// If response is not valid JSON, send a JSON error
			errorResponse := map[string]string{
				"error": "Invalid JSON response from upstream",
			}
			jsonError, _ := json.Marshal(errorResponse)
			w.Header().Set("Content-Type", "application/json")
			w.Write(jsonError)
			return
		}

		// Send the validated JSON response
		w.Write(bodyBytes)
	} else {
		// For non-JSON responses, copy as-is
		io.Copy(w, resp.Body)
	}

	// 4. Wait for the goroutine(s) to finish before the function exits.
	// The client has already received its response and is not blocked by this.
	wg.Wait()
}
