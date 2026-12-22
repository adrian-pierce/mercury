all:
	@clear
	@go build -o mcx ./package_manager
	@go build -o mcx-build ./build_system
