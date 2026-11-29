# Builds judged's image together with the images of its languages. Run
# from this directory: docker buildx bake. A language added under
# languages/ needs a target here and a line in the Dockerfile.

group "default" {
  targets = ["judged"]
}

target "lang-c" {
  context = "languages/c"
}

target "lang-python" {
  context = "languages/python"
}

target "lang-go" {
  context = "languages/go"
}

target "judged" {
  context = "."
  contexts = {
    lang-c      = "target:lang-c"
    lang-python = "target:lang-python"
    lang-go     = "target:lang-go"
  }
  tags = ["codeatrophy-judged:dev"]
}
