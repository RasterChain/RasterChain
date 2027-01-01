"""Create the RasterChain overlay for the pinned Core-Geth execution code."""
from hashlib import sha256
import json

STATE_PROCESSOR_DIGEST = "c2adb6069bcc8a9c8b72dd1ff7ecb04f5cf368630907de4e03322d49b5a982ec"
FORK_CHOICE_DIGEST = "8725c772b53ad69f92dc1009787ec18f66d92c9af1662dc0cc36e1daaf540ad7"
BEFORE_TRANSITION = "// Mutate the block and state according to any hard-fork specs"
FINALIZE = "p.engine.Finalize(p.bc, header, statedb, block.Transactions(), block.Uncles(), withdrawals)"
FORK_CHOICE_TAIL = "\t// Accept the new header as the chain head if the transition\n"

BEGIN = """raster, ok := p.engine.(interface {
		BeginRasterBlock(*types.Header, *types.Header, *state.StateDB) error
		CompleteRasterBlock(*types.Header, *state.StateDB) error
	})
	if !ok {
		return nil, nil, 0, fmt.Errorf("RasterChain state processor requires a RasterChain engine")
	}
	if header.Number == nil || !header.Number.IsUint64() || header.Number.Sign() == 0 {
		return nil, nil, 0, fmt.Errorf("invalid RasterChain block number")
	}
	parent := p.bc.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return nil, nil, 0, fmt.Errorf("missing RasterChain parent")
	}
	if err := raster.BeginRasterBlock(parent, header, statedb); err != nil {
		return nil, nil, 0, err
	}
	"""

COMPLETE = """if err := raster.CompleteRasterBlock(header, statedb); err != nil {
		return nil, nil, 0, err
	}"""


def pinned_source(path, digest, *markers):
    blob = path.read_bytes()
    if sha256(blob).hexdigest() != digest or any(blob.count(marker.encode()) != 1 for marker in markers):
        raise ValueError("pinned upstream context changed in " + path.name)
    return blob.decode("utf8")


def make_overlay(source, output):
    if output.is_relative_to(source):
        raise ValueError("use an overlay directory outside the Core-Geth source tree")
    processor = source / "core/state_processor.go"
    processor_text = pinned_source(processor, STATE_PROCESSOR_DIGEST, BEFORE_TRANSITION, FINALIZE)
    processor_text = processor_text.replace(BEFORE_TRANSITION, BEGIN + BEFORE_TRANSITION).replace(FINALIZE, COMPLETE)

    choice = source / "core/forkchoice.go"
    choice_text = pinned_source(choice, FORK_CHOICE_DIGEST, FORK_CHOICE_TAIL).split(FORK_CHOICE_TAIL)[0]
    choice_text = choice_text.replace('\t"time"\n', '').replace('\t"github.com/ethereum/go-ethereum/common"\n', '')
    choice_text = choice_text.replace(
        "// In the td mode, the new head is chosen if the corresponding\n"
        "// total difficulty is higher. In the extern mode, the trusted\n"
        "// header is always selected as the head.\n",
        "// Prefer higher total verified work, then the lower header hash.\n",
    )
    choice_text += """\tdiff := externTd.Cmp(localTD)
\treturn diff > 0 || (diff == 0 && extern.Hash().Hex() < current.Hash().Hex()), nil
}
"""

    output.mkdir(parents=True, exist_ok=True)
    replace = {}
    for path, text in ((processor, processor_text), (choice, choice_text)):
        dest = output / path.name
        dest.write_text(text, encoding="utf8", newline="\n")
        replace[str(path)] = str(dest)
    overlay = output / "overlay.json"
    overlay.write_text(json.dumps({"Replace": replace}, indent=2) + "\n", encoding="utf8", newline="\n")
    return overlay
