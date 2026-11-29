import importlib.util
import pathlib
import tempfile
import unittest
spec=importlib.util.spec_from_file_location('prune',pathlib.Path(__file__).with_name('prune-releases.py'))
prune=importlib.util.module_from_spec(spec); spec.loader.exec_module(prune)

class ReleaseTest(unittest.TestCase):
    def test_retains_two_and_ignores_unmanaged_files(self):
        with tempfile.TemporaryDirectory() as d:
            root=pathlib.Path(d)
            paths=[root/(s*64) for s in 'abc']
            for p in paths:p.mkdir()
            (root/'notes').mkdir();(root/('d'*64)).symlink_to(paths[0],target_is_directory=True)
            self.assertEqual(prune.candidates(root,paths[0],paths[1]),[paths[2]])
            with self.assertRaises(ValueError):prune.candidates(root,root.parent,paths[1])

if __name__=='__main__':unittest.main()
