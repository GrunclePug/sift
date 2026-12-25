APP      = sift
VERSION  = 0.11.10
PREFIX  ?= /usr/local

GO       = go
TEMPL    = $(GO) tool templ
TAILWIND = tools/tailwindcss
TAILWIND_VERSION      = v4.3.1
TAILWIND_SHA256_X64   = 2526d063ba03b71f9a3ea7d5cee14f0aec147f117f222d5adc97b1d736d45999
TAILWIND_SHA256_ARM64 = 3d662377a86d71c43b549dc06b90db4586b4acd412bf827a3268e951661e5adf

# The viewer revision that sift's panel and its packer build from.
VIEWER_REPO = https://github.com/poipoi300/Mixed-Media-Spatial-Renderer
VIEWER_REV  = e9be5da3ed87c3af41c0e47855d0b258d595ff06
PACKER      = tools/bin/spatial-viewer-pack

ENV_FILE ?= .env

LDFLAGS  = -s -w -X main.Version=$(VERSION)
