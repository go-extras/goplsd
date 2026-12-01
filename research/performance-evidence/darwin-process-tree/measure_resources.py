"""Run the indexed MCP harness with experimental Darwin resource samples."""

from pathlib import Path
import statistics
import sys

from darwin_tree import DarwinTree

sys.path.insert(0, str(Path.cwd() / 'scripts'))
import scale_indexed_mcp as benchmark


class SampledTree(benchmark.shared.ProductTree):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.darwin = DarwinTree()
        self.darwin_peak = None
        self.darwin_peak_roles = None
        self.valid_darwin_samples = 0
        self.rejected_darwin_samples = 0
        opened.append(self)

    def poll(self):
        while not self.stop.is_set():
            sample = self.sample(memory=True)
            footprint = sample['physicalFootprintBytes']
            if footprint is None:
                self.rejected_darwin_samples += 1
            elif footprint > 0:
                self.valid_darwin_samples += 1
                if footprint > (self.darwin_peak or 0):
                    self.darwin_peak = footprint
                    self.darwin_peak_roles = sample['physicalFootprintByRoleBytes']
            self.stop.wait(self.sample_interval)

    def sample(self, *, memory=False):
        with self.lock:
            roots = self.roots.copy()
        sample = self.darwin.sample(roots, memory=memory)
        return sample if sample is not None else {key: None for key in (
            'cpuSeconds', 'physicalFootprintBytes', 'physicalFootprintByRoleBytes', 'pssBytes',
            'processCount', 'rootProcessCount', 'descriptors')}


def execute_cell(args, runtime, targets, row, fixture, expected):
    try:
        run_cell(args, runtime, targets, row, fixture, expected)
    finally:
        if opened:
            tree = opened.pop()
            steady = [x['physicalFootprintBytes'] for x in row.get('steady', [])]
            row['steadyPhysicalFootprintBytes'] = statistics.median(steady) if steady and None not in steady else None
            peaks = [x for x in (tree.darwin_peak, *steady) if x is not None]
            row['peakPhysicalFootprintBytes'] = max(peaks) if peaks else None
            peak_roles = tree.darwin_peak_roles
            for sample in row.get('steady', []):
                if sample['physicalFootprintBytes'] == row['peakPhysicalFootprintBytes']:
                    peak_roles = sample.get('physicalFootprintByRoleBytes')
            row['peakPhysicalFootprintByRoleBytes'] = peak_roles
            row['darwinPeriodicSamples'] = {'observed': tree.valid_darwin_samples,
                                            'rejected': tree.rejected_darwin_samples}


opened = []
run_cell = benchmark.execute_cell
benchmark.shared.ProductTree = SampledTree
benchmark.execute_cell = execute_cell
benchmark.main()
