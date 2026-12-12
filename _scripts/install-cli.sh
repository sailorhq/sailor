source const.sh

echo "Installing sailor CLI version $VERSION"

cd ..
go build -o sailor -ldflags "-X main.Version=$VERSION" cmd/cli/main.go
mkdir -p "$HOME/.sailor/bin"
mv sailor "$HOME/.sailor/bin/sailor"
chmod +x "$HOME/.sailor/bin/sailor"
